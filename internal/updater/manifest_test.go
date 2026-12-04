package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"testing"
)

// The keys .github/scripts/update_manifest.py writes.
func releaseManifest() *Manifest {
	p := func(name string) Platform {
		return Platform{URL: "https://example.test/" + name, Signature: "sig-" + name}
	}
	return &Manifest{Version: "1.0.0", Platforms: map[string]Platform{
		"windows-x86_64":        p("setup.exe"),
		"windows-x86_64-nsis":   p("setup.exe"),
		"windows-x86_64-msi":    p("x64.msi"),
		"darwin-aarch64":        p("macos-universal.app.tar.gz"),
		"darwin-x86_64":         p("macos-universal.app.tar.gz"),
		"linux-x86_64-appimage": p("linux-x64.AppImage"),
		"linux-x86_64-deb":      p("linux-x64.deb"),
		"linux-x86_64-rpm":      p("linux-x64.rpm"),
	}}
}

func TestDefaultTargets(t *testing.T) {
	cases := []struct {
		goos, goarch string
		want         []string
	}{
		{"windows", "amd64", []string{"windows-x86_64-nsis", "windows-x86_64"}},
		{"darwin", "arm64", []string{"darwin-aarch64"}},
		{"darwin", "amd64", []string{"darwin-x86_64"}},
		{"linux", "amd64", []string{"linux-x86_64"}},
	}
	for _, c := range cases {
		if got := DefaultTargets(c.goos, c.goarch); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s/%s: %v, want %v", c.goos, c.goarch, got, c.want)
		}
	}
}

func TestSelect(t *testing.T) {
	m := releaseManifest()
	for target, want := range map[string]string{
		"linux-x86_64-appimage": "linux-x64.AppImage",
		"linux-x86_64-deb":      "linux-x64.deb",
		"linux-x86_64-rpm":      "linux-x64.rpm",
		"darwin-aarch64":        "macos-universal.app.tar.gz",
	} {
		key, p, err := m.Select(target)
		if err != nil || key != target || p.URL != "https://example.test/"+want {
			t.Errorf("%s: %s %v %v", target, key, p, err)
		}
	}
	if _, _, err := m.Select("linux-aarch64-deb"); err == nil {
		t.Error("missing target selected")
	}
	// No target: the defaults of this machine (none for Linux, whose
	// installable copies always name a target).
	key, _, err := m.Select("")
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64":
		if key != "windows-x86_64-nsis" {
			t.Errorf("default key %s %v", key, err)
		}
	case "darwin/arm64", "darwin/amd64":
		if err != nil {
			t.Errorf("default key: %v", err)
		}
	case "linux/amd64":
		if err == nil {
			t.Errorf("linux default selected %s", key)
		}
	}
	// An entry without a signature is never picked.
	m.Platforms["linux-x86_64-deb"] = Platform{URL: "https://example.test/x.deb"}
	if _, _, err := m.Select("linux-x86_64-deb"); err == nil {
		t.Error("unsigned entry selected")
	}
}

func TestFetchManifest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"version":"v2.0.1","notes":"n","pub_date":"2026-01-01T00:00:00Z","platforms":{"windows-x86_64":{"url":"https://x/a.exe","signature":"s"}}}`))
	}))
	defer srv.Close()
	m, err := FetchManifest(context.Background(), srv.Client(), srv.URL+"/latest.json")
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "2.0.1" || m.Notes != "n" || m.Platforms["windows-x86_64"].URL != "https://x/a.exe" {
		t.Fatalf("%+v", m)
	}
	if _, err := FetchManifest(context.Background(), srv.Client(), srv.URL+"/missing"); err == nil {
		t.Fatal("404 accepted")
	}
}
