package legacystore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ncruces/go-sqlite3"
)

// WebKit (macOS and WebKitGTK) keeps localStorage in SQLite:
//
//	CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE,
//	                        value BLOB NOT NULL ON CONFLICT FAIL)
//
// with each value stored as UTF-16 (native order, little-endian on every Mac
// and PC WebKit runs on). Two layouts exist:
//
//   - legacy: one file per origin in the localStorage folder, named after the
//     origin's database identifier, tauri_localhost_0.localstorage;
//   - unified origin storage (WebKit 2.38+/Safari 16.x+): one folder per
//     origin, <root>/<hash of top origin>/<hash of frame origin>, holding an
//     "origin" file with the serialized origins and
//     LocalStorage/localstorage.sqlite3. WebKit moves a legacy file there the
//     first time the origin's storage is opened.
const (
	unifiedFileName = "localstorage.sqlite3"
	legacyFileName  = "tauri_localhost_0.localstorage"
	// How deep under a root the files are looked for: unified storage sits at
	// WebsiteData/Default/<hash>/<hash>/LocalStorage/localstorage.sqlite3.
	maxSearchDepth = 7
)

// FindWebKitDatabases lists the WebKit localStorage databases of the Tauri
// origin (tauri://localhost) under roots, the most likely first: unified
// storage whose origin file names tauri, then legacy files, then unified
// storage without an origin file.
func FindWebKitDatabases(roots []string) []string {
	var tauri, legacy, unknown []string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == root {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if depth(root, path) > maxSearchDepth {
					return filepath.SkipDir
				}
				return nil
			}
			switch name := d.Name(); {
			case name == legacyFileName:
				legacy = append(legacy, path)
			case name == unifiedFileName:
				// <origin folder>/LocalStorage/localstorage.sqlite3
				origin, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(path)), "origin"))
				switch {
				case err != nil:
					unknown = append(unknown, path)
				case containsFold(origin, "tauri"):
					tauri = append(tauri, path)
				}
			}
			return nil
		})
	}
	return append(append(tauri, legacy...), unknown...)
}

func depth(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

// ReadWebKit returns the Keys found in the WebKit localStorage database at
// path, read from a copy opened read-only.
func ReadWebKit(path string) (map[string]string, error) {
	tmp, err := os.MkdirTemp("", "lowquery-legacy-webkit-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	copyPath := filepath.Join(tmp, "localstorage.sqlite3")
	if err := copyFile(path, copyPath, false); err != nil {
		return nil, fmt.Errorf("copying %s: %w", path, err)
	}
	// The write-ahead log may hold the latest writes.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := copyFile(path+suffix, copyPath+suffix, true); err != nil {
			return nil, fmt.Errorf("copying %s%s: %w", path, suffix, err)
		}
	}
	values, err := readItemTable(copyPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return values, nil
}

func readItemTable(path string) (found map[string]string, err error) {
	conn, err := sqlite3.OpenFlags(path, sqlite3.OPEN_READONLY)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	stmt, _, err := conn.Prepare(`SELECT key, value FROM ItemTable`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	found = map[string]string{}
	for stmt.Step() {
		key, err := webKitString(stmt, 0)
		if err != nil || !wanted(key) {
			continue
		}
		value, err := webKitString(stmt, 1)
		if err != nil {
			return nil, fmt.Errorf("value of %s: %w", key, err)
		}
		found[key] = value
	}
	return found, stmt.Err()
}

// webKitString reads a column WebKit wrote: TEXT as SQLite returns it, a BLOB
// as UTF-16LE.
func webKitString(stmt *sqlite3.Stmt, col int) (string, error) {
	switch stmt.ColumnType(col) {
	case sqlite3.BLOB:
		return decodeUTF16LE(stmt.ColumnRawBlob(col))
	case sqlite3.TEXT:
		return stmt.ColumnText(col), nil
	case sqlite3.NULL:
		return "", errors.New("null")
	}
	return stmt.ColumnText(col), nil
}
