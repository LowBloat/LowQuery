// Package legacystore reads what the Tauri builds of LowQuery kept in their
// webview's localStorage (editor drafts, export preferences, sidebar width),
// so the Go build, which runs on another origin and data folder, can carry it
// over on its first start.
//
// Where the Tauri builds kept it:
//
//   - Windows (WebView2, origin http://tauri.localhost): a Chromium LevelDB at
//     %LOCALAPPDATA%\dev.lowbloat.lowquery\EBWebView\Default\Local Storage\leveldb.
//   - macOS (WKWebView, origin tauri://localhost): SQLite files under
//     ~/Library/WebKit/dev.lowbloat.lowquery/WebsiteData, either the legacy
//     LocalStorage/tauri_localhost_0.localstorage or, with WebKit's unified
//     origin storage, Default/<hash>/<hash>/LocalStorage/localstorage.sqlite3.
//   - Linux (WebKitGTK, origin tauri://localhost): the same SQLite files under
//     ~/.local/share/dev.lowbloat.lowquery (localstorage/ or storage/).
//
// Every source is read from a temporary copy, never in place: the old app
// may still be running and holding it.
package legacystore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"
)

// Keys are the localStorage entries carried over, and the only ones read.
var Keys = []string{
	"lowquery.tabs.v1",       // editor drafts (src/lib/state/workspace.svelte.ts)
	"lowquery.export.v1",     // export preferences (src/lib/state/transfer.svelte.ts)
	"lowquery.sidebar.width", // sidebar width (src/App.svelte)
}

// identifier is the Tauri bundle identifier, which named the data folders.
const identifier = "dev.lowbloat.lowquery"

// Read returns the Keys found in the Tauri builds' storage on this machine,
// or an empty map. It never fails: problems are logged.
func Read() map[string]string {
	found, err := read(runtime.GOOS, environment())
	if err != nil {
		log.Printf("legacy storage: %v", err)
	}
	if found == nil {
		found = map[string]string{}
	}
	return found
}

// env holds the folders the sources are found from.
type env struct {
	home, localAppData, xdgDataHome string
}

func environment() env {
	home, _ := os.UserHomeDir()
	return env{home: home, localAppData: os.Getenv("LOCALAPPDATA"), xdgDataHome: os.Getenv("XDG_DATA_HOME")}
}

func read(goos string, e env) (map[string]string, error) {
	switch goos {
	case "windows":
		if e.localAppData == "" {
			return nil, nil
		}
		dir := filepath.Join(e.localAppData, identifier, "EBWebView", "Default", "Local Storage", "leveldb")
		return ReadLevelDB(dir, ChromiumOrigins)
	case "darwin", "linux":
		found := map[string]string{}
		var errs []error
		for _, db := range FindWebKitDatabases(webKitRoots(goos, e)) {
			values, err := ReadWebKit(db)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			for k, v := range values {
				if _, seen := found[k]; !seen {
					found[k] = v
				}
			}
		}
		return found, errors.Join(errs...)
	}
	return nil, nil
}

// webKitRoots are the folders that may hold the WebKit storage of the Tauri
// builds, most likely first.
func webKitRoots(goos string, e env) []string {
	if e.home == "" {
		return nil
	}
	if goos == "darwin" {
		// WebKit names the folder after the bundle identifier; an unbundled
		// binary gets its process name instead.
		lib := filepath.Join(e.home, "Library", "WebKit")
		return []string{filepath.Join(lib, identifier), filepath.Join(lib, "lowquery"), filepath.Join(lib, "LowQuery")}
	}
	data := e.xdgDataHome
	if data == "" {
		data = filepath.Join(e.home, ".local", "share")
	}
	return []string{filepath.Join(data, identifier), filepath.Join(data, "lowquery")}
}

// wanted reports whether key is one of Keys.
func wanted(key string) bool {
	for _, k := range Keys {
		if k == key {
			return true
		}
	}
	return false
}

// decodeUTF16LE decodes little-endian UTF-16, the encoding WebKit and
// Chromium store strings in.
func decodeUTF16LE(b []byte) (string, error) {
	if len(b)%2 != 0 {
		return "", fmt.Errorf("odd UTF-16 length %d", len(b))
	}
	units := make([]uint16, len(b)/2)
	for i := range units {
		units[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(units)), nil
}

// decodeLatin1 decodes ISO-8859-1: each byte is the code point.
func decodeLatin1(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b))
	for _, c := range b {
		sb.WriteRune(rune(c))
	}
	return sb.String()
}

// copyFile copies src to dst. A missing source is not an error when
// optional is set.
func copyFile(src, dst string, optional bool) error {
	in, err := os.Open(src)
	if err != nil {
		if optional && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// containsFold reports whether b contains s, ignoring ASCII case.
func containsFold(b []byte, s string) bool {
	return bytes.Contains(bytes.ToLower(b), []byte(strings.ToLower(s)))
}
