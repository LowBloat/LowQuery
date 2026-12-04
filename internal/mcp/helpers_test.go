package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/engines"
	"github.com/LowBloat/LowQuery/internal/model"
)

// testClient talks to a server over in-memory pipes, as an MCP client does
// over stdio.
type testClient struct {
	t      *testing.T
	in     *io.PipeWriter
	lines  chan string
	nextID int
}

// startClient serves dir with the time limit; the server stops (and closes
// its sessions) when the test ends.
func startClient(t *testing.T, dir string, timeout time.Duration) (*testClient, *server) {
	t.Helper()
	s := newServer(dir, timeout)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		s.serve(context.Background(), inR, outW)
		_ = outW.Close()
		close(done)
	}()
	lines := make(chan string, 100_000)
	go func() {
		r := bufio.NewReader(outR)
		for {
			l, err := r.ReadString('\n')
			if l != "" {
				lines <- l
			}
			if err != nil {
				close(lines)
				return
			}
		}
	}()
	c := &testClient{t: t, in: inW, lines: lines, nextID: 1}
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Errorf("the server did not stop")
		}
	})
	return c, s
}

func (c *testClient) sendRaw(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

func (c *testClient) recv() map[string]any {
	c.t.Helper()
	select {
	case line, ok := <-c.lines:
		if !ok {
			c.t.Fatal("the server closed its output")
		}
		if !strings.HasSuffix(line, "\n") || strings.Contains(strings.TrimSuffix(line, "\n"), "\n") {
			c.t.Fatalf("not one line: %q", line)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			c.t.Fatalf("reply is not JSON: %v: %s", err, line)
		}
		return m
	case <-time.After(60 * time.Second):
		c.t.Fatal("no reply")
	}
	return nil
}

func (c *testClient) request(method string, params any) map[string]any {
	c.t.Helper()
	id := c.nextID
	c.nextID++
	msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	c.sendRaw(string(msg))
	reply := c.recv()
	if reply["id"] != float64(id) {
		c.t.Fatalf("reply to %v instead of %d: %v", reply["id"], id, reply)
	}
	return reply
}

func (c *testClient) initialize(version string) map[string]any {
	c.t.Helper()
	r := c.request("initialize", map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
	})
	c.sendRaw(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return r
}

func (c *testClient) call(tool string, args map[string]any) map[string]any {
	c.t.Helper()
	r := c.request("tools/call", map[string]any{"name": tool, "arguments": args})
	result, ok := r["result"].(map[string]any)
	if !ok {
		c.t.Fatalf("%s: no result: %v", tool, r)
	}
	return result
}

// ---------------------------------------------------------------------------
// Reading results

func textOf(result map[string]any) string {
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	first, _ := content[0].(map[string]any)
	s, _ := first["text"].(string)
	return s
}

func isErr(result map[string]any) bool { return result["isError"] == true }

func structuredOf(result map[string]any) map[string]any {
	s, _ := result["structuredContent"].(map[string]any)
	return s
}

func arr(v any) []any {
	a, _ := v.([]any)
	return a
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// rowsOf returns the rows of a result as text, nil for NULL.
func rowsOf(result map[string]any) [][]*string {
	out := [][]*string{}
	for _, r := range arr(structuredOf(result)["rows"]) {
		row := []*string{}
		for _, v := range arr(r) {
			if s, ok := v.(string); ok {
				row = append(row, &s)
			} else {
				row = append(row, nil)
			}
		}
		out = append(out, row)
	}
	return out
}

// showRows writes rows with NULL as <nil>, for comparisons.
func showRows(rows [][]*string) string {
	parts := []string{}
	for _, row := range rows {
		cells := []string{}
		for _, v := range row {
			if v == nil {
				cells = append(cells, "<nil>")
			} else {
				cells = append(cells, *v)
			}
		}
		parts = append(parts, "["+strings.Join(cells, ", ")+"]")
	}
	return strings.Join(parts, " ")
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ---------------------------------------------------------------------------
// Databases

func env(name string) string { return os.Getenv(name) }

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func port(name string, fallback uint16) uint16 {
	var p uint16
	if _, err := fmt.Sscan(os.Getenv(name), &p); err == nil && p != 0 {
		return p
	}
	return fallback
}

func execOn(ctx context.Context, s drivers.Session, sql string) (*model.ExecResult, error) {
	return s.Execute(ctx, model.ExecRequest{SQL: sql})
}

// sqliteProfile is a profile for the SQLite file at path.
func sqliteProfile(id, name, path string, access model.AiAccess) model.ConnectionProfile {
	p := model.DefaultProfile()
	p.ID = id
	p.Name = name
	p.Engine = model.SQLite
	p.Database = path
	p.AiAccess = access
	return p
}

// makeDB creates the teams/users test database at path.
func makeDB(t *testing.T, path string) {
	t.Helper()
	p := sqliteProfile("", "", path, "off")
	p.CreateFile = true
	ctx := context.Background()
	s, err := engines.Open(ctx, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, sql := range []string{
		"CREATE TABLE teams (id INTEGER PRIMARY KEY, name TEXT NOT NULL)",
		"CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, team_id INTEGER REFERENCES teams(id), bio TEXT)",
		"INSERT INTO teams VALUES (1, 'core')",
		"INSERT INTO users VALUES (1, 'Ann', 1, NULL), (2, 'Bob', 1, 'line1\nline2'), (3, 'Cid', NULL, NULL)",
	} {
		if _, err := execOn(ctx, s, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// scalarOf reads one value from the SQLite file at path, on a session of
// its own.
func scalarOf(t *testing.T, path, sql string) string {
	t.Helper()
	ctx := context.Background()
	s, err := engines.Open(ctx, sqliteProfile("", "", path, "off"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := execOn(ctx, s, sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return cellText(r.Rows[0], 0)
}

func writeProfiles(t *testing.T, dir string, profiles ...model.ConnectionProfile) {
	t.Helper()
	data, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "connections.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

type apperrError = apperr.Error
