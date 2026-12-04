// Package importers imports connection profiles from other database tools.
//
// Each tool finds its configuration files on this machine (defaultFiles)
// and turns one file into candidates (parse). Passwords read from a tool's
// store stay in this process: the preview only says that one exists, and
// Apply writes it straight to the OS credential store.
package importers

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/profiles"
)

// ImportTool is the tool a file comes from.
type ImportTool string

const (
	DBeaver      ImportTool = "dbeaver"
	DataGrip     ImportTool = "datagrip"
	PgAdmin      ImportTool = "pgadmin"
	SQLDeveloper ImportTool = "sql-developer"
)

var tools = []ImportTool{DBeaver, DataGrip, PgAdmin, SQLDeveloper}

// ImportSource is a configuration file found on this machine.
type ImportSource struct {
	Tool ImportTool `json:"tool"`
	// Where it comes from, such as the DBeaver project name.
	Label string `json:"label"`
	Path  string `json:"path"`
	// Connections LowQuery can import from it.
	Count int     `json:"count"`
	Error *string `json:"error"`
}

// ImportCandidate is one connection that can be imported.
type ImportCandidate struct {
	// Stable within the file (the tool's own id when it has one).
	Key string `json:"key"`
	// The profile to create; ID is empty.
	Profile model.ConnectionProfile `json:"profile"`
	// Folder or group in the tool, shown in the preview.
	Folder *string `json:"folder"`
	// A password can be imported with the connection.
	HasPassword bool `json:"hasPassword"`
	// Settings that could not be carried over (SSH tunnels, driver
	// options...).
	Warnings []string `json:"warnings"`
}

// SkippedConnection is a connection in the file that LowQuery cannot use.
type SkippedConnection struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type ImportPreview struct {
	Tool       ImportTool          `json:"tool"`
	Path       string              `json:"path"`
	Candidates []ImportCandidate   `json:"candidates"`
	Skipped    []SkippedConnection `json:"skipped"`
	// Notes about the whole file (for example, passwords kept in a store
	// LowQuery cannot read).
	Notes []string `json:"notes"`
}

type ImportResult struct {
	Created   int `json:"created"`
	Passwords int `json:"passwords"`
}

// parsed is what a tool returns for one file. passwords is keyed by
// candidate key and never leaves the Go side.
type parsed struct {
	candidates []ImportCandidate
	skipped    []SkippedConnection
	notes      []string
	passwords  map[string]string
}

func newParsed() *parsed { return &parsed{passwords: map[string]string{}} }

func (p *parsed) skip(name, reason string) {
	p.skipped = append(p.skipped, SkippedConnection{Name: name, Reason: reason})
}

// source is a file found by a tool: a label and a path.
type source struct {
	label string
	path  string
}

func defaultFiles(tool ImportTool) []source {
	switch tool {
	case DBeaver:
		return dbeaverFiles()
	case DataGrip:
		return datagripFiles()
	case PgAdmin:
		return pgadminFiles()
	case SQLDeveloper:
		return sqldeveloperFiles()
	}
	return nil
}

func parse(tool ImportTool, path string) (*parsed, error) {
	var p *parsed
	var err error
	switch tool {
	case DBeaver:
		p, err = parseDBeaver(path)
	case DataGrip:
		p, err = parseDataGrip(path)
	case PgAdmin:
		p, err = parsePgAdmin(path)
	case SQLDeveloper:
		p, err = parseSQLDeveloper(path)
	default:
		return nil, apperr.Invalidf("Unknown import tool %q.", string(tool))
	}
	if err != nil {
		return nil, err
	}
	for i := range p.candidates {
		c := &p.candidates[i]
		c.Profile.ID = ""
		if strings.TrimSpace(c.Profile.Name) == "" {
			c.Profile.Name = c.Profile.Host
		}
		_, c.HasPassword = p.passwords[c.Key]
		if c.Warnings == nil {
			c.Warnings = []string{}
		}
	}
	return p, nil
}

// Detect lists the configuration files of every supported tool found on
// this machine.
func Detect() []ImportSource {
	out := []ImportSource{}
	for _, tool := range tools {
		for _, f := range defaultFiles(tool) {
			src := ImportSource{Tool: tool, Label: f.label, Path: f.path}
			if p, err := parse(tool, f.path); err != nil {
				msg := apperr.From(err).Message
				src.Error = &msg
			} else {
				src.Count = len(p.candidates)
			}
			out = append(out, src)
		}
	}
	return out
}

// Preview reads one tool file and lists what can be imported (without
// passwords).
func Preview(tool ImportTool, path string) (*ImportPreview, error) {
	p, err := parse(tool, path)
	if err != nil {
		return nil, err
	}
	out := &ImportPreview{
		Tool:       tool,
		Path:       path,
		Candidates: p.candidates,
		Skipped:    p.skipped,
		Notes:      p.notes,
	}
	if out.Candidates == nil {
		out.Candidates = []ImportCandidate{}
	}
	if out.Skipped == nil {
		out.Skipped = []SkippedConnection{}
	}
	if out.Notes == nil {
		out.Notes = []string{}
	}
	return out, nil
}

// Apply creates the profiles of the chosen candidates. The file is read
// again so passwords never travel through the interface.
func Apply(store *profiles.Store, tool ImportTool, path string, keys []string, withPasswords bool) (*ImportResult, error) {
	p, err := parse(tool, path)
	if err != nil {
		return nil, err
	}
	result := &ImportResult{}
	for _, key := range keys {
		var c *ImportCandidate
		for i := range p.candidates {
			if p.candidates[i].Key == key {
				c = &p.candidates[i]
				break
			}
		}
		if c == nil {
			return nil, apperr.New(apperr.Invalid,
				"The file changed since it was read. Open it again to import.")
		}
		var password *string
		if withPasswords {
			if pw, ok := p.passwords[key]; ok {
				password = &pw
				delete(p.passwords, key)
			}
		}
		profile := c.Profile
		profile.SavePassword = profile.SavePassword || password != nil
		if password != nil {
			result.Passwords++
		}
		if _, err := store.Save(profile, password); err != nil {
			return nil, err
		}
		result.Created++
	}
	return result, nil
}

// dirs are the user folders the importers search; tests replace them.
var dirs = struct {
	// The user's home directory.
	home func() string
	// Roaming application data on Windows, ~/Library/Application Support
	// on macOS and $XDG_CONFIG_HOME (or ~/.config) on Linux.
	config func() string
	// %APPDATA% on Windows, ~/Library/Application Support on macOS and
	// $XDG_DATA_HOME (or ~/.local/share) on Linux.
	data func() string
}{userHome, userConfig, userData}

func userHome() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

func userConfig() string {
	if runtime.GOOS == "linux" || runtime.GOOS == "freebsd" || runtime.GOOS == "openbsd" || runtime.GOOS == "netbsd" {
		return xdg("XDG_CONFIG_HOME", ".config")
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return d
}

func userData() string {
	switch runtime.GOOS {
	case "windows", "darwin", "ios":
		return userConfig()
	}
	return xdg("XDG_DATA_HOME", filepath.Join(".local", "share"))
}

// xdg is an absolute XDG folder variable, else the folder under home.
func xdg(env, fallback string) string {
	if d := os.Getenv(env); filepath.IsAbs(d) {
		return d
	}
	if h := userHome(); h != "" {
		return filepath.Join(h, fallback)
	}
	return ""
}

func isFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// fileID identifies a file for de-duplication: the resolved path, with
// forward slashes, lowercase where file names ignore case.
func fileID(path string, fold bool) string {
	id := path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		if abs, err := filepath.Abs(r); err == nil {
			id = abs
		}
	}
	id = strings.ReplaceAll(id, `\`, "/")
	if fold {
		id = strings.ToLower(id)
	}
	return id
}

// ioError is an I/O failure as the Rust io::Error read: the OS message
// without the operation and path.
func ioError(err error) *apperr.Error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return apperr.New(apperr.Internal, err.Error())
}
