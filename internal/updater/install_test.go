package updater

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

type tarEntry struct {
	name, body, link string
	dir              bool
}

func writeTarGz(t *testing.T, path string, entries []tarEntry) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o755}
		switch {
		case e.dir:
			h.Typeflag = tar.TypeDir
		case e.link != "":
			h.Typeflag, h.Linkname = tar.TypeSymlink, e.link
		default:
			h.Typeflag, h.Size, h.Mode = tar.TypeReg, int64(len(e.body)), 0o644
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExtractAppBundle(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "LowQuery.app.tar.gz")
	entries := []tarEntry{
		{name: "LowQuery.app/", dir: true},
		{name: "LowQuery.app/Contents/", dir: true},
		{name: "LowQuery.app/Contents/Info.plist", body: "<plist/>"},
		{name: "LowQuery.app/Contents/MacOS/LowQuery", body: "binary"},
	}
	if runtime.GOOS != "windows" {
		entries = append(entries,
			tarEntry{name: "LowQuery.app/Contents/Frameworks/X.framework/Versions/A/X", body: "lib"},
			tarEntry{name: "LowQuery.app/Contents/Frameworks/X.framework/Versions/Current", link: "A"})
	}
	writeTarGz(t, archive, entries)
	dest := filepath.Join(dir, "new.app")
	if err := extractAppBundle(archive, dest); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dest, "Contents", "MacOS", "LowQuery"))
	if err != nil || string(b) != "binary" {
		t.Fatalf("%q %v", b, err)
	}
	if runtime.GOOS != "windows" {
		b, err := os.ReadFile(filepath.Join(dest, "Contents", "Frameworks", "X.framework", "Versions", "Current", "X"))
		if err != nil || string(b) != "lib" {
			t.Fatalf("symlink: %q %v", b, err)
		}
	}
}

func TestExtractAppBundleRejectsEscapes(t *testing.T) {
	cases := [][]tarEntry{
		{{name: "LowQuery.app/../../evil", body: "x"}},
		{{name: "/etc/evil", body: "x"}},
		{{name: "LowQuery.app/Contents/link", link: "../../../etc"}},
		{{name: "LowQuery.app/Contents/link", link: "/etc"}},
		{{name: "LowQuery.app/", dir: true}},
	}
	for i, entries := range cases {
		dir := t.TempDir()
		archive := filepath.Join(dir, "a.tar.gz")
		writeTarGz(t, archive, entries)
		if err := extractAppBundle(archive, filepath.Join(dir, "out")); err == nil {
			t.Errorf("case %d extracted", i)
		}
		if _, err := os.Stat(filepath.Join(dir, "evil")); err == nil {
			t.Errorf("case %d escaped", i)
		}
	}
}

func TestReplaceFile(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "LowQuery.AppImage")
	next := filepath.Join(t.TempDir(), "new.AppImage")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("\x7fELFnew"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceFile(current, next); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(current)
	if string(b) != "\x7fELFnew" {
		t.Fatalf("content %q", b)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(current); info.Mode().Perm() != 0o755 {
			t.Fatalf("mode %v", info.Mode())
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestCheckFormat(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := map[string]string{
		"appimage": write("a.AppImage", "\x7fELF\x02\x01"),
		"deb":      write("a.deb", "!<arch>\ndebian-binary"),
		"rpm":      write("a.rpm", "\xed\xab\xee\xdb\x03\x00"),
	}
	for channel, file := range ok {
		if err := checkFormat(channel, file); err != nil {
			t.Errorf("%s: %v", channel, err)
		}
	}
	bad := write("bad", "<html>")
	for _, channel := range []string{"appimage", "deb", "rpm"} {
		if err := checkFormat(channel, bad); err == nil {
			t.Errorf("%s accepted html", channel)
		}
	}
	if !errors.Is(checkFormat("portable", bad), ErrCannotInstall) {
		t.Error("portable channel accepted")
	}
	switch runtime.GOOS {
	case "windows":
		if checkFormat("installer", write("s.exe", "MZ\x90")) != nil || checkFormat("installer", bad) == nil {
			t.Error("windows setup check")
		}
	case "darwin":
		if checkFormat("installer", write("a.tar.gz", "\x1f\x8b\x08")) != nil || checkFormat("installer", bad) == nil {
			t.Error("mac archive check")
		}
	}
}

// Install checks the signature before anything else, so a package changed
// after its download is never run. (A valid package is never installed
// here: that would run the setup.)
func TestInstallRejectsTamperedPackage(t *testing.T) {
	data := []byte(readTestdata(t, "payload.bin"))
	data[0] ^= 1
	path := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	pkg := &Package{Version: "1.2.3", Path: path, Signature: readTestdata(t, "payload.bin.sig")}
	policy := Policy{Channel: "installer", CanInstall: true, Path: t.TempDir()}
	if err := Install(pkg, policy, readTestdata(t, "throwaway.key.pub")); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
	if err := Install(pkg, Policy{Channel: "portable"}, readTestdata(t, "throwaway.key.pub")); !errors.Is(err, ErrCannotInstall) {
		t.Fatalf("portable: %v", err)
	}
}
