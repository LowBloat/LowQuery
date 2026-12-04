package mcp

// Activity log of AI agents: one JSON object per line in ai-activity.jsonl
// next to connections.json. The MCP server appends, the app reads the tail
// to show what agents did.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// auditMaxBytes: the log is cut to its newest half when it grows past this
// size.
const auditMaxBytes = 8 * 1024 * 1024

// AuditEntry is one tool call made by an AI agent. Its JSON shape is the
// AiActivity type of src/lib/api.ts.
type AuditEntry struct {
	// RFC 3339 time in UTC, with milliseconds.
	At string `json:"at"`
	// MCP client name and version from initialize ("claude-ai 0.1.0").
	Client string `json:"client"`
	// Tool name ("query", "execute", "describe_table"...).
	Tool           string  `json:"tool"`
	ConnectionID   *string `json:"connectionId"`
	ConnectionName *string `json:"connectionName"`
	// SQL text, or the object/pattern for catalog tools.
	Detail *string `json:"detail"`
	OK     bool    `json:"ok"`
	// Rows returned or affected.
	Rows      *uint64 `json:"rows"`
	Error     *string `json:"error"`
	ElapsedMs uint64  `json:"elapsedMs"`
}

// auditMu keeps the appends of concurrent calls whole.
var auditMu sync.Mutex

// LogPath is the activity log in configDir.
func LogPath(configDir string) string {
	return filepath.Join(configDir, "ai-activity.jsonl")
}

// appendAudit adds one entry. Failures to write the log never fail the
// tool call.
func appendAudit(configDir string, entry AuditEntry) {
	auditMu.Lock()
	defer auditMu.Unlock()
	path := LogPath(configDir)
	_ = os.MkdirAll(configDir, 0o755)
	if info, err := os.Stat(path); err == nil && info.Size() > auditMaxBytes {
		_ = trimAudit(path)
	}
	line, err := marshal(entry)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// trimAudit keeps the newest half of the log.
func trimAudit(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if _, err := f.Seek(info.Size()/2, io.SeekStart); err != nil {
		f.Close()
		return err
	}
	reader := bufio.NewReader(f)
	if _, err := reader.ReadString('\n'); err != nil && err != io.EOF { // partial line
		f.Close()
		return err
	}
	rest, err := io.ReadAll(reader)
	f.Close()
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, rest, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadRecent returns the newest limit entries of the activity log, newest
// first. A missing log is an empty one.
func ReadRecent(configDir string, limit int) ([]AuditEntry, error) {
	out := []AuditEntry{}
	data, err := os.ReadFile(LogPath(configDir))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, apperr.Internalf("%v", err)
	}
	lines := strings.Split(string(data), "\n")
	for i := len(lines) - 1; i >= 0 && len(out) < limit; i-- {
		line := strings.TrimSuffix(lines[i], "\r")
		if line == "" {
			continue
		}
		var e AuditEntry
		if json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

// ClearActivity deletes the activity log.
func ClearActivity(configDir string) error {
	auditMu.Lock()
	defer auditMu.Unlock()
	err := os.Remove(LogPath(configDir))
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return apperr.Internalf("%v", err)
}
