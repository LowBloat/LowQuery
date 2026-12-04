package importers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHome points the importers at empty user folders in a temp dir, so no
// test reads the real tool files of this machine. It returns the home.
func fakeHome(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	config := filepath.Join(root, "config")
	data := filepath.Join(root, "data")
	for _, d := range []string{home, config, data} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	saved := dirs
	dirs.home = func() string { return home }
	dirs.config = func() string { return config }
	dirs.data = func() string { return data }
	t.Cleanup(func() { dirs = saved })
	for _, env := range []string{"SQLITE_PATH", "PGPASSFILE", "SQLDEVELOPER_USER_DIR"} {
		t.Setenv(env, "")
	}
	return home
}

// writeFile writes text to rel under dir, creating folders.
func writeFile(t *testing.T, dir, rel, text string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func find(t *testing.T, p *parsed, key string) *ImportCandidate {
	t.Helper()
	for i := range p.candidates {
		if p.candidates[i].Key == key {
			return &p.candidates[i]
		}
	}
	t.Fatalf("missing %s", key)
	return nil
}

func skipped(t *testing.T, p *parsed, name string) string {
	t.Helper()
	for _, s := range p.skipped {
		if s.Name == name {
			return s.Reason
		}
	}
	t.Fatalf("not skipped: %s", name)
	return ""
}

func anyContains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func errMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
