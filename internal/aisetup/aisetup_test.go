package aisetup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/ojson"
)

func readDoc(t *testing.T, path string) *ojson.Object {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := ojson.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return ojson.Obj(v)
}

func TestAddsEntryAndKeepsTheRest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude_desktop_config.json")
	if err := os.WriteFile(path, []byte(`{"theme":"dark","mcpServers":{"other":{"command":"x"}},"zeta":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := `C:\Apps\LowQuery\lowquery.exe`
	if err := writeEntry(path, mcpServers, exe); err != nil {
		t.Fatal(err)
	}
	doc := readDoc(t, path)
	if strings.Join(doc.Keys(), ",") != "theme,mcpServers,zeta" {
		t.Fatal(doc.Keys())
	}
	servers := doc.Field("mcpServers")
	if servers.Field("other").Get("command") != "x" {
		t.Fatal("other server changed")
	}
	if args, _ := servers.Field("lowquery").Get("args").([]any); len(args) != 1 || args[0] != "mcp" {
		t.Fatal(args)
	}
	if !isConfigured(path, mcpServers, exe) {
		t.Fatal("not configured")
	}
	if _, err := os.Stat(filepath.Join(dir, "claude_desktop_config.json.lowquery-backup")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "claude_desktop_config.lowquery-tmp")); err == nil {
		t.Fatal("temporary file left behind")
	}

	vs := filepath.Join(dir, "mcp.json")
	if err := writeEntry(vs, vsCode, "/usr/bin/lowquery"); err != nil {
		t.Fatal(err)
	}
	if readDoc(t, vs).Field("servers").Field("lowquery").Get("type") != "stdio" {
		t.Fatal("no stdio type")
	}

	if err := os.WriteFile(vs, []byte("{ // comment\n}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if e := apperr.From(writeEntry(vs, vsCode, "x")); e == nil || e.Kind != apperr.Invalid || !strings.Contains(e.Message, "comments") {
		t.Fatal(e)
	}
	if err := os.WriteFile(vs, []byte("[1]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if e := apperr.From(writeEntry(vs, vsCode, "x")); e == nil || e.Message != "The configuration file does not hold a JSON object." {
		t.Fatal(e)
	}
	if err := os.WriteFile(vs, []byte(`{"servers": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if e := apperr.From(writeEntry(vs, vsCode, "x")); e == nil || e.Message != "The servers section of the configuration is not an object." {
		t.Fatal(e)
	}
	// A BOM and an empty file are accepted; a missing folder is created.
	if err := os.WriteFile(vs, []byte("\xEF\xBB\xBF{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeEntry(vs, vsCode, "x"); err != nil {
		t.Fatal(err)
	}
	if err := writeEntry(filepath.Join(dir, "new", "dir", "mcp.json"), vsCode, "x"); err != nil {
		t.Fatal(err)
	}
}

func TestSnippetsQuotePaths(t *testing.T) {
	if got := quoteShell("/usr/bin/lowquery"); got != "/usr/bin/lowquery" {
		t.Fatal(got)
	}
	if got := quoteShell(`C:\Program Files\LowQuery\lowquery.exe`); got != `"C:\Program Files\LowQuery\lowquery.exe"` {
		t.Fatal(got)
	}
	if got := tomlString(`C:\a`); got != `"C:\\a"` {
		t.Fatal(got)
	}
	want := "{\n  \"servers\": {\n    \"lowquery\": {\n      \"type\": \"stdio\",\n      \"command\": \"C:\\\\a<b>\",\n      \"args\": [\n        \"mcp\"\n      ]\n    }\n  }\n}"
	if got := snippet(vsCode, `C:\a<b>`); got != want {
		t.Fatalf("%s", got)
	}
}

// fakeDirs points the clients at folders in a temp dir.
func fakeDirs(t *testing.T) (home, config, local string) {
	t.Helper()
	root := t.TempDir()
	home, config, local = filepath.Join(root, "home"), filepath.Join(root, "config"), filepath.Join(root, "local")
	saved := dirs
	dirs.home = func() string { return home }
	dirs.config = func() string { return config }
	dirs.localData = func() string { return local }
	dirs.packaged = func() bool { return false }
	t.Cleanup(func() { dirs = saved })
	t.Setenv("APPIMAGE", "")
	return
}

// The Microsoft Store copy can't write under AppData where the client reads
// it, so those clients are set up by hand; files in the home folder are
// written as usual.
func TestStoreCopyLeavesAppDataClientsByHand(t *testing.T) {
	home, config, local := fakeDirs(t)
	dirs.packaged = func() bool { return true }
	for _, dir := range []string{
		filepath.Join(home, ".cursor"),
		filepath.Join(config, "Code", "User"),
		filepath.Join(local, "Packages", "Claude_pzs8sxrjxfjjc", "LocalCache", "Roaming", "Claude"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Setup()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"claude-desktop": true, "vscode": true, "cursor": false, "windsurf": false, "gemini": false}
	for _, c := range s.Clients {
		if byHand, ok := want[c.ID]; ok && (c.ByHand != byHand || c.ConfigPath == nil) {
			t.Fatalf("%s: %+v", c.ID, c)
		}
	}
	if _, err := ConnectClient("vscode"); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Fatal(err)
	}
	if path, err := ConnectClient("cursor"); err != nil || path != filepath.Join(home, ".cursor", "mcp.json") {
		t.Fatal(path, err)
	}

	dirs.packaged = func() bool { return false }
	if _, err := ConnectClient("vscode"); err != nil {
		t.Fatal(err)
	}
}

func TestWithin(t *testing.T) {
	root := filepath.Join(t.TempDir(), "AppData")
	for path, want := range map[string]bool{
		filepath.Join(root, "Claude", "x.json"): true,
		root:                                    false,
		filepath.Join(root+"2", "x.json"):       false,
		filepath.Dir(root):                      false,
	} {
		if got := within(root, path); got != want {
			t.Errorf("within(%q, %q) = %v", root, path, got)
		}
	}
}

func TestSetupListsClients(t *testing.T) {
	home, config, local := fakeDirs(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Cursor is installed and already configured; Claude Desktop comes
	// from the Microsoft Store.
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeEntry(filepath.Join(home, ".cursor", "mcp.json"), mcpServers, exe); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(local, "Packages", "Claude_pzs8sxrjxfjjc", "LocalCache", "Roaming", "Claude")
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	s, err := Setup()
	if err != nil {
		t.Fatal(err)
	}
	if s.Command != exe || len(s.Args) != 1 || s.Args[0] != "mcp" {
		t.Fatalf("%+v", s)
	}
	var ids []string
	byID := map[string]AiClient{}
	for _, c := range s.Clients {
		ids = append(ids, c.ID)
		byID[c.ID] = c
	}
	if strings.Join(ids, ",") != "claude-desktop,claude-code,cursor,vscode,windsurf,gemini,codex" {
		t.Fatal(ids)
	}
	if c := byID["claude-desktop"]; !c.Installed || c.Configured || c.ConfigPath == nil ||
		*c.ConfigPath != filepath.Join(store, "claude_desktop_config.json") {
		t.Fatalf("%+v", c)
	}
	if c := byID["cursor"]; !c.Installed || !c.Configured || c.SnippetKind != "json" {
		t.Fatalf("%+v", c)
	}
	if c := byID["vscode"]; c.Installed || c.ConfigPath == nil || *c.ConfigPath != filepath.Join(config, "Code", "User", "mcp.json") {
		t.Fatalf("%+v", c)
	}
	if c := byID["claude-code"]; !c.Installed || c.ConfigPath != nil || c.SnippetKind != "shell" ||
		!strings.HasPrefix(c.Snippet, "claude mcp add --scope user lowquery -- ") {
		t.Fatalf("%+v", c)
	}
	if c := byID["codex"]; c.Installed || c.SnippetKind != "toml" || !strings.HasPrefix(c.Snippet, "[mcp_servers.lowquery]\ncommand = ") {
		t.Fatalf("%+v", c)
	}

	data, err := json.Marshal(byID["codex"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"configPath":null`) || !strings.Contains(string(data), `"snippetKind":"toml"`) {
		t.Fatal(string(data))
	}

	t.Setenv("APPIMAGE", "/tmp/LowQuery.AppImage")
	if s, _ := Setup(); s.Command != "/tmp/LowQuery.AppImage" {
		t.Fatal(s.Command)
	}
}

func TestConnectClient(t *testing.T) {
	home, _, _ := fakeDirs(t)
	path, err := ConnectClient("gemini")
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(home, ".gemini", "settings.json") {
		t.Fatal(path)
	}
	exe, _ := os.Executable()
	if !isConfigured(path, mcpServers, exe) {
		t.Fatal("not configured")
	}
	if _, err := ConnectClient("codex"); apperr.From(err).Message != "This client is configured by hand." {
		t.Fatal(err)
	}
}
