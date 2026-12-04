package legacystore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// ChromiumOrigins are the origins the Tauri builds served the interface from
// in WebView2: http://tauri.localhost, or https:// with useHttpsScheme.
var ChromiumOrigins = []string{"http://tauri.localhost", "https://tauri.localhost"}

// Chromium's localStorage LevelDB keeps each item under
//
//	"_" + origin + "\x00" + encoded key
//
// and an encoded string (key or value) is one format byte followed by the
// characters: 0x01 for Latin-1, one byte each; 0x00 for UTF-16LE.
const (
	chromiumUTF16  = 0x00
	chromiumLatin1 = 0x01
)

// ReadLevelDB returns the Keys stored for any of origins in the Chromium
// localStorage LevelDB at dir. A missing folder yields an empty map.
func ReadLevelDB(dir string, origins []string) (map[string]string, error) {
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "lowquery-legacy-leveldb-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := copyLevelDB(dir, tmp); err != nil {
		return nil, fmt.Errorf("copying %s: %w", dir, err)
	}
	db, err := leveldb.OpenFile(tmp, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		// A copy taken while the old app was writing may need its manifest
		// rebuilt; the copy is ours to repair.
		db, err = leveldb.RecoverFile(tmp, nil)
		if err != nil {
			return nil, fmt.Errorf("opening %s: %w", dir, err)
		}
	}
	defer db.Close()

	found := map[string]string{}
	for _, origin := range origins {
		prefix := []byte("_" + origin + "\x00")
		it := db.NewIterator(util.BytesPrefix(prefix), nil)
		for it.Next() {
			key, err := decodeChromium(it.Key()[len(prefix):])
			if err != nil || !wanted(key) {
				continue
			}
			if _, seen := found[key]; seen {
				continue
			}
			value, err := decodeChromium(it.Value())
			if err != nil {
				return nil, fmt.Errorf("value of %s: %w", key, err)
			}
			found[key] = value
		}
		it.Release()
		if err := it.Error(); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// copyLevelDB copies the database files of src into dst, leaving out LOCK,
// which the old app may hold, and the text logs.
func copyLevelDB(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || name == "LOCK" || name == "LOG" || strings.HasPrefix(name, "LOG.") {
			continue
		}
		if err := copyFile(filepath.Join(src, name), filepath.Join(dst, name), true); err != nil {
			return err
		}
	}
	return nil
}

func decodeChromium(b []byte) (string, error) {
	if len(b) == 0 {
		return "", errors.New("empty string encoding")
	}
	switch b[0] {
	case chromiumLatin1:
		return decodeLatin1(b[1:]), nil
	case chromiumUTF16:
		return decodeUTF16LE(b[1:])
	}
	return "", fmt.Errorf("unknown string format 0x%02x", b[0])
}
