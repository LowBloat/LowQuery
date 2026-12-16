// Package aisetup sets up AI clients to start "lowquery mcp": the command to
// run, the configuration each client expects, and adding LowQuery to the
// JSON configuration files of the clients that have one.
package aisetup

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/msix"
	"github.com/LowBloat/LowQuery/internal/ojson"
)

// serverName is the name of the server entry in client configurations.
const serverName = "lowquery"

type AiSetup struct {
	// Executable that runs the MCP server (<command> mcp).
	Command string     `json:"command"`
	Args    []string   `json:"args"`
	Clients []AiClient `json:"clients"`
}

type AiClient struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Configuration file LowQuery can update, when the client has one.
	ConfigPath *string `json:"configPath"`
	// The file is under AppData and this is the Microsoft Store copy, whose
	// writes there Windows keeps in the package's own folder, out of the
	// client's sight: the snippet goes in by hand.
	ByHand bool `json:"byHand"`
	// The client seems installed (its configuration folder exists).
	Installed bool `json:"installed"`
	// The configuration already starts this LowQuery.
	Configured bool `json:"configured"`
	// What to paste or run, for clients configured by hand.
	Snippet string `json:"snippet"`
	// "json", "toml" or "shell", for highlighting.
	SnippetKind string `json:"snippetKind"`
}

// jsonStyle is how a client's JSON file lists servers.
type jsonStyle int

const (
	// { "mcpServers": { name: { command, args } } } (Claude Desktop,
	// Cursor, Windsurf, Gemini CLI).
	mcpServers jsonStyle = iota
	// { "servers": { name: { type: "stdio", command, args } } } (VS Code).
	vsCode
)

type jsonClient struct {
	id    string
	name  string
	style jsonStyle
	// Candidate files in order; the first whose folder exists is used.
	paths []string
}

// dirs are the user folders clients keep their files in, and whether this is
// the Microsoft Store copy; tests replace them.
var dirs = struct {
	home, config, localData func() string
	packaged                func() bool
}{userHome, userConfig, userLocalData, isPackaged}

func isPackaged() bool { return msix.FamilyName() != "" }

func userHome() string {
	h, _ := os.UserHomeDir()
	return h
}

// userConfig is %APPDATA% on Windows, ~/Library/Application Support on
// macOS and $XDG_CONFIG_HOME (or ~/.config) elsewhere.
func userConfig() string {
	switch runtime.GOOS {
	case "windows", "darwin", "ios", "plan9":
		d, _ := os.UserConfigDir()
		return d
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(d) {
		return d
	}
	if h := userHome(); h != "" {
		return filepath.Join(h, ".config")
	}
	return ""
}

// userLocalData is %LOCALAPPDATA% on Windows (only used there).
func userLocalData() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	return os.Getenv("LOCALAPPDATA")
}

// serverCommand is the executable to start. An AppImage runs from a
// temporary mount, so its own path ($APPIMAGE) is the stable one; the
// Microsoft Store build's folder changes with every version, so it is started
// through its execution alias.
func serverCommand() (string, error) {
	if appimage := os.Getenv("APPIMAGE"); appimage != "" {
		return appimage, nil
	}
	if msix.FamilyName() != "" {
		if alias := msix.AliasPath(); alias != "" {
			return alias, nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "", ioError(err)
	}
	return exe, nil
}

func join(base string, parts ...string) string {
	if base == "" {
		// Like Rust's PathBuf::default().join: a relative path.
		return filepath.Join(parts...)
	}
	return filepath.Join(append([]string{base}, parts...)...)
}

func jsonClients() []jsonClient {
	home := dirs.home()
	config := dirs.config()
	var claude []string
	// The Microsoft Store build keeps its files in a virtualized folder.
	if local := dirs.localData(); local != "" {
		if entries, err := os.ReadDir(filepath.Join(local, "Packages")); err == nil {
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "Claude_") {
					claude = append(claude, filepath.Join(local, "Packages", e.Name(),
						"LocalCache", "Roaming", "Claude", "claude_desktop_config.json"))
				}
			}
		}
	}
	claude = append(claude, join(config, "Claude", "claude_desktop_config.json"))
	return []jsonClient{
		{"claude-desktop", "Claude Desktop", mcpServers, claude},
		{"cursor", "Cursor", mcpServers, []string{join(home, ".cursor", "mcp.json")}},
		{"vscode", "VS Code", vsCode, []string{join(config, "Code", "User", "mcp.json")}},
		{"windsurf", "Windsurf", mcpServers, []string{join(home, ".codeium", "windsurf", "mcp_config.json")}},
		{"gemini", "Gemini CLI", mcpServers, []string{join(home, ".gemini", "settings.json")}},
	}
}

// byHand reports whether the Microsoft Store copy must leave path to the user:
// Windows virtualizes a package's writes to %APPDATA% and %LOCALAPPDATA%, so a
// file LowQuery wrote there would not be the one the client reads.
func byHand(path string) bool {
	if !dirs.packaged() {
		return false
	}
	for _, root := range []string{dirs.config(), dirs.localData()} {
		if root != "" && within(root, path) {
			return true
		}
	}
	return false
}

// within reports whether path is inside the folder root.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// parentExists reports whether the folder of path exists.
func parentExists(path string) bool {
	dir := filepath.Dir(path)
	return dir != path && exists(dir)
}

// pickPath is the first path whose folder exists, else the last one.
func pickPath(paths []string) string {
	for _, p := range paths {
		if parentExists(p) {
			return p
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return paths[len(paths)-1]
}

func entry(style jsonStyle, command string) *ojson.Object {
	e := ojson.NewObject()
	if style == vsCode {
		e.Set("type", "stdio")
	}
	e.Set("command", command)
	e.Set("args", []any{"mcp"})
	return e
}

func serversKey(style jsonStyle) string {
	if style == vsCode {
		return "servers"
	}
	return "mcpServers"
}

func snippet(style jsonStyle, command string) string {
	servers := ojson.NewObject()
	servers.Set(serverName, entry(style, command))
	doc := ojson.NewObject()
	doc.Set(serversKey(style), servers)
	out, err := ojson.Pretty(doc)
	if err != nil {
		return ""
	}
	return string(out)
}

// isConfigured reports whether the file's server entry already starts
// command.
func isConfigured(path string, style jsonStyle, command string) bool {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return false
	}
	doc, err := ojson.Parse(data)
	if err != nil {
		return false
	}
	c, ok := ojson.Obj(doc).Field(serversKey(style)).Field(serverName).Get("command").(string)
	return ok && c == command
}

func quoteShell(s string) string {
	plain := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte(`/\:._-`, c) >= 0) {
			plain = false
			break
		}
	}
	if plain {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func tomlString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// Setup returns the MCP server command and the configuration of each AI
// client.
func Setup() (*AiSetup, error) {
	command, err := serverCommand()
	if err != nil {
		return nil, err
	}
	var clients []AiClient
	for _, c := range jsonClients() {
		path := pickPath(c.paths)
		client := AiClient{
			ID:          c.id,
			Name:        c.name,
			Snippet:     snippet(c.style, command),
			SnippetKind: "json",
		}
		if path != "" {
			client.ConfigPath = &path
			client.ByHand = byHand(path)
			client.Installed = parentExists(path)
			client.Configured = isConfigured(path, c.style, command)
		}
		clients = append(clients, client)
	}
	home := dirs.home()
	claudeCode := AiClient{
		ID:          "claude-code",
		Name:        "Claude Code",
		Installed:   exists(join(home, ".claude")),
		Snippet:     "claude mcp add --scope user " + serverName + " -- " + quoteShell(command) + " mcp",
		SnippetKind: "shell",
	}
	clients = append(clients[:1], append([]AiClient{claudeCode}, clients[1:]...)...)
	clients = append(clients, AiClient{
		ID:          "codex",
		Name:        "Codex",
		Installed:   exists(join(home, ".codex")),
		Snippet:     "[mcp_servers." + serverName + "]\ncommand = " + tomlString(command) + "\nargs = [\"mcp\"]",
		SnippetKind: "toml",
	})
	return &AiSetup{Command: command, Args: []string{"mcp"}, Clients: clients}, nil
}

// ConnectClient adds (or updates) the LowQuery entry in a client's JSON
// configuration, keeping everything else, and returns the file's path. The
// previous file is kept as <file>.lowquery-backup.
func ConnectClient(id string) (string, error) {
	command, err := serverCommand()
	if err != nil {
		return "", err
	}
	var client *jsonClient
	for _, c := range jsonClients() {
		if c.id == id {
			client = &c
			break
		}
	}
	if client == nil {
		return "", apperr.New(apperr.Invalid, "This client is configured by hand.")
	}
	path := pickPath(client.paths)
	if path == "" {
		return "", apperr.New(apperr.Invalid, "Could not find the client configuration folder.")
	}
	if byHand(path) {
		return "", apperr.New(apperr.Invalid,
			"The Microsoft Store version of LowQuery can't edit this file. Add the snippet by hand.")
	}
	if err := writeEntry(path, client.style, command); err != nil {
		return "", err
	}
	return path, nil
}

func writeEntry(path string, style jsonStyle, command string) error {
	var doc any
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		doc = ojson.NewObject()
	case err != nil:
		return ioError(err)
	case !utf8.Valid(data):
		return apperr.New(apperr.Internal, "stream did not contain valid UTF-8")
	case strings.TrimSpace(string(data)) == "":
		doc = ojson.NewObject()
	default:
		text := strings.TrimLeft(string(data), string(rune(0xFEFF)))
		if doc, err = ojson.Parse([]byte(text)); err != nil {
			return apperr.New(apperr.Invalid,
				"The configuration file is not plain JSON (it may have comments). Add the snippet by hand.")
		}
	}
	root := ojson.Obj(doc)
	if root == nil {
		return apperr.New(apperr.Invalid, "The configuration file does not hold a JSON object.")
	}
	key := serversKey(style)
	if !root.Has(key) {
		root.Set(key, ojson.NewObject())
	}
	servers := root.Field(key)
	if servers == nil {
		return apperr.New(apperr.Invalid, "The servers section of the configuration is not an object.")
	}
	servers.Set(serverName, entry(style, command))
	if exists(path) {
		if err := copyFile(path, path+".lowquery-backup"); err != nil {
			return ioError(err)
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return ioError(err)
	}
	out, err := ojson.Pretty(root)
	if err != nil {
		return apperr.Internalf("%v", err)
	}
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".lowquery-tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o644); err != nil {
		return ioError(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return ioError(err)
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ioError is an I/O failure as the Rust io::Error read: the OS message
// without the operation and path.
func ioError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return apperr.New(apperr.Internal, err.Error())
}
