package legacystore

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/ncruces/go-sqlite3"
	"github.com/syndtr/goleveldb/leveldb"
)

const drafts = `{"drafts":[{"id":"a","title":"Query 1","sql":"select 'ação' -- ✓"}],"active":"a"}`

func utf16le(s string) []byte {
	units := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(units))
	for i, u := range units {
		b[2*i], b[2*i+1] = byte(u), byte(u>>8)
	}
	return b
}

func latin1(s string) []byte {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		b = append(b, byte(r))
	}
	return b
}

// chromium encodes s the way Chromium's localStorage does: Latin-1 when it
// fits, UTF-16LE otherwise.
func chromium(s string) []byte {
	for _, r := range s {
		if r > 0xff {
			return append([]byte{chromiumUTF16}, utf16le(s)...)
		}
	}
	return append([]byte{chromiumLatin1}, latin1(s)...)
}

func chromiumKey(origin, key string) []byte {
	return append([]byte("_"+origin+"\x00"), chromium(key)...)
}

func writeLevelDB(t *testing.T, dir string, entries map[string][]byte) {
	t.Helper()
	db, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range entries {
		if err := db.Put([]byte(k), v, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReadLevelDB(t *testing.T) {
	dir := t.TempDir()
	writeLevelDB(t, dir, map[string][]byte{
		"VERSION":                     []byte("1"),
		"META:http://tauri.localhost": {0x08, 0x01},
		string(chromiumKey("http://tauri.localhost", "lowquery.tabs.v1")):       chromium(drafts),
		string(chromiumKey("http://tauri.localhost", "lowquery.sidebar.width")): chromium("312"),
		string(chromiumKey("http://tauri.localhost", "lowquery.theme")):         chromium("dark"),
		// Another origin's value for a wanted key is not ours.
		string(chromiumKey("http://localhost:1420", "lowquery.export.v1")): chromium(`{"format":"csv"}`),
		// A UTF-16 key.
		"_http://tauri.localhost\x00\x00" + string(utf16le("lowquery.export.v1")): chromium(`{"format":"sql","content":"all"}`),
	})
	got, err := ReadLevelDB(dir, ChromiumOrigins)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"lowquery.tabs.v1":       drafts,
		"lowquery.sidebar.width": "312",
		"lowquery.export.v1":     `{"format":"sql","content":"all"}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	// The original is read through a copy: its lock stays as it was.
	if _, err := os.Stat(filepath.Join(dir, "LOCK")); err != nil {
		t.Fatal(err)
	}
}

// The old app may be running and hold the database: the copy leaves its
// LOCK out, and the latest writes are still in the unflushed log.
func TestReadLevelDBWhileOpen(t *testing.T) {
	dir := t.TempDir()
	db, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Put(chromiumKey("http://tauri.localhost", "lowquery.sidebar.width"), chromium("300"), nil); err != nil {
		t.Fatal(err)
	}
	got, err := ReadLevelDB(dir, ChromiumOrigins)
	if err != nil {
		t.Fatal(err)
	}
	if got["lowquery.sidebar.width"] != "300" {
		t.Fatalf("got %q", got)
	}
}

func TestReadLevelDBMissing(t *testing.T) {
	got, err := ReadLevelDB(filepath.Join(t.TempDir(), "none"), ChromiumOrigins)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestDecodeChromium(t *testing.T) {
	for _, s := range []string{"", "plain", "ação", "✓ 漢字 😀"} {
		got, err := decodeChromium(chromium(s))
		if err != nil || got != s {
			t.Errorf("%q: got %q, %v", s, got, err)
		}
	}
	if _, err := decodeChromium([]byte{0x07, 'x'}); err == nil {
		t.Error("unknown format accepted")
	}
	if _, err := decodeChromium([]byte{chromiumUTF16, 'x'}); err == nil {
		t.Error("odd UTF-16 accepted")
	}
}

// writeWebKit creates a WebKit localStorage database with values stored the
// way WebKit stores them: key as TEXT, value as a UTF-16LE BLOB.
func writeWebKit(t *testing.T, path string, items map[string]string, wal bool) (closeDB func()) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if wal {
		if err := conn.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0`); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB NOT NULL ON CONFLICT FAIL)`); err != nil {
		t.Fatal(err)
	}
	stmt, _, err := conn.Prepare(`INSERT INTO ItemTable VALUES (?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range items {
		if err := stmt.BindText(1, k); err != nil {
			t.Fatal(err)
		}
		if err := stmt.BindBlob(2, utf16le(v)); err != nil {
			t.Fatal(err)
		}
		if err := stmt.Exec(); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	return func() { conn.Close() }
}

func TestReadWebKit(t *testing.T) {
	path := filepath.Join(t.TempDir(), legacyFileName)
	writeWebKit(t, path, map[string]string{
		"lowquery.tabs.v1":       drafts,
		"lowquery.export.v1":     `{"format":"csv","content":"data"}`,
		"lowquery.sidebar.width": "250",
		"other":                  "x",
	}, false)()
	got, err := ReadWebKit(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"lowquery.tabs.v1":       drafts,
		"lowquery.export.v1":     `{"format":"csv","content":"data"}`,
		"lowquery.sidebar.width": "250",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// With the old app running, the latest writes may be only in the WAL.
func TestReadWebKitWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), unifiedFileName)
	closeDB := writeWebKit(t, path, map[string]string{"lowquery.sidebar.width": "222"}, true)
	defer closeDB()
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Skipf("no WAL file: %v", err)
	}
	got, err := ReadWebKit(path)
	if err != nil {
		t.Fatal(err)
	}
	if got["lowquery.sidebar.width"] != "222" {
		t.Fatalf("got %q", got)
	}
}

func TestFindWebKitDatabases(t *testing.T) {
	home := t.TempDir()
	mac := filepath.Join(home, "Library", "WebKit", identifier, "WebsiteData")
	legacy := filepath.Join(mac, "LocalStorage", legacyFileName)
	unified := filepath.Join(mac, "Default", "XXsalted", "YYsalted", "LocalStorage", unifiedFileName)
	other := filepath.Join(mac, "Default", "AAother", "BBother", "LocalStorage", unifiedFileName)
	unknown := filepath.Join(mac, "Default", "CC", "DD", "LocalStorage", unifiedFileName)
	for _, p := range []string{legacy, unified, other, unknown} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// WebKit's serialized origins: protocol, host and port of the top and
	// frame origins.
	origin := func(dir string, s string) {
		if err := os.WriteFile(filepath.Join(dir, "origin"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin(filepath.Join(mac, "Default", "XXsalted", "YYsalted"), "\x05\x00\x00\x00tauri\x09\x00\x00\x00localhost\x00\x05\x00\x00\x00tauri\x09\x00\x00\x00localhost\x00")
	origin(filepath.Join(mac, "Default", "AAother", "BBother"), "\x05\x00\x00\x00https\x0b\x00\x00\x00example.com\x00")

	got := FindWebKitDatabases(webKitRoots("darwin", env{home: home}))
	want := []string{unified, legacy, unknown}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestReadMacAndLinux(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			home := t.TempDir()
			var legacyPath, unifiedDir string
			if goos == "darwin" {
				base := filepath.Join(home, "Library", "WebKit", identifier, "WebsiteData")
				legacyPath = filepath.Join(base, "LocalStorage", legacyFileName)
				unifiedDir = filepath.Join(base, "Default", "h1", "h2")
			} else {
				base := filepath.Join(home, ".local", "share", identifier)
				legacyPath = filepath.Join(base, "localstorage", legacyFileName)
				unifiedDir = filepath.Join(base, "storage", "h1", "h2")
			}
			// The unified database wins for a key both have; the legacy file
			// fills in what it lacks.
			writeWebKit(t, filepath.Join(unifiedDir, "LocalStorage", unifiedFileName), map[string]string{"lowquery.tabs.v1": drafts}, false)()
			if err := os.WriteFile(filepath.Join(unifiedDir, "origin"), []byte("tauri localhost"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeWebKit(t, legacyPath, map[string]string{"lowquery.tabs.v1": "old", "lowquery.sidebar.width": "260"}, false)()

			got, err := read(goos, env{home: home})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"lowquery.tabs.v1": drafts, "lowquery.sidebar.width": "260"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %q\nwant %q", got, want)
			}
		})
	}
}

func TestReadWindows(t *testing.T) {
	local := t.TempDir()
	dir := filepath.Join(local, identifier, "EBWebView", "Default", "Local Storage", "leveldb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeLevelDB(t, dir, map[string][]byte{string(chromiumKey("http://tauri.localhost", "lowquery.tabs.v1")): chromium(drafts)})
	got, err := read("windows", env{localAppData: local})
	if err != nil || got["lowquery.tabs.v1"] != drafts {
		t.Fatalf("got %q, %v", got, err)
	}
	// Nothing installed: empty, no error.
	got, err = read("windows", env{localAppData: t.TempDir()})
	if err != nil || len(got) != 0 {
		t.Fatalf("got %q, %v", got, err)
	}
}

// TestRealLevelDB checks a copy of a real Tauri WebView2 localStorage folder,
// named by LQ_LEGACY_LEVELDB. It prints key names and value sizes only: the
// drafts are the user's SQL.
func TestRealLevelDB(t *testing.T) {
	dir := os.Getenv("LQ_LEGACY_LEVELDB")
	if dir == "" {
		t.Skip("LQ_LEGACY_LEVELDB not set")
	}
	got, err := ReadLevelDB(dir, ChromiumOrigins)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("%s: %d characters", k, len([]rune(got[k])))
	}
	if len(got) == 0 {
		t.Error("no keys found")
	}
	if v, ok := got["lowquery.tabs.v1"]; ok && !strings.HasPrefix(v, "{") {
		t.Error("drafts are not JSON")
	}
}
