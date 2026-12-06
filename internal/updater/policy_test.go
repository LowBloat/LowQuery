package updater

import (
	"os"
	"path/filepath"
	"testing"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
}

func target(p Policy) string {
	if p.Target == nil {
		return ""
	}
	return *p.Target
}

func TestDetectWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "LowQuery")
	exe := filepath.Join(dir, "lowquery.exe")
	touch(t, exe)
	env := func(locations ...string) Env {
		return Env{GOOS: "windows", GOARCH: "amd64", Exe: exe, InstallLocations: func() []string { return locations }}
	}

	// No uninstall.exe: a copied folder, even if registered.
	if p := Detect(env(dir)); p.Channel != "portable" || p.CanInstall {
		t.Fatalf("without uninstall.exe: %+v", p)
	}
	touch(t, filepath.Join(dir, "uninstall.exe"))
	// The setup writes InstallLocation in quotes.
	for _, loc := range []string{dir, `"` + dir + `"`, dir + string(filepath.Separator)} {
		p := Detect(env(loc))
		if p.Channel != "installer" || !p.CanInstall || p.Target != nil || p.Path != dir {
			t.Fatalf("registered at %s: %+v", loc, p)
		}
	}
	// Registered somewhere else, or not at all.
	if p := Detect(env(filepath.Join(t.TempDir(), "Other"))); p.Channel != "portable" {
		t.Fatalf("other location: %+v", p)
	}
	if p := Detect(env()); p.Channel != "portable" {
		t.Fatalf("unregistered: %+v", p)
	}
}

// The Store build: whatever folder it runs from, the Store updates it.
func TestDetectWindowsStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "LowBloat.LowQuery_0.6.0.0_x64__abc")
	exe := filepath.Join(dir, "lowquery.exe")
	touch(t, exe)
	touch(t, filepath.Join(dir, "uninstall.exe"))
	env := Env{
		GOOS: "windows", GOARCH: "amd64", Exe: exe,
		InstallLocations: func() []string { return []string{dir} },
		Package:          func() string { return "LowBloat.LowQuery_abc" },
	}
	if p := Detect(env); p.Channel != "store" || p.CanInstall || p.Target != nil {
		t.Fatalf("store: %+v", p)
	}
	env.Package = func() string { return "" }
	if p := Detect(env); p.Channel != "installer" {
		t.Fatalf("unpackaged: %+v", p)
	}
}

func TestDetectMac(t *testing.T) {
	apps := t.TempDir()
	exe := filepath.Join(apps, "LowQuery.app", "Contents", "MacOS", "LowQuery")
	writable := true
	env := Env{GOOS: "darwin", GOARCH: "arm64", Exe: exe, Writable: func(dir string) bool {
		if dir != apps {
			t.Errorf("probed %s, want %s", dir, apps)
		}
		return writable
	}}
	if p := Detect(env); p.Channel != "installer" || !p.CanInstall || p.Path != filepath.Join(apps, "LowQuery.app") || p.Target != nil {
		t.Fatalf("writable: %+v", p)
	}
	writable = false
	if p := Detect(env); p.Channel != "installer" || p.CanInstall {
		t.Fatalf("read-only folder: %+v", p)
	}
	env.Exe = filepath.Join(apps, "lowquery")
	if p := Detect(env); p.Channel != "portable" || p.CanInstall {
		t.Fatalf("outside a bundle: %+v", p)
	}
}

func TestDetectLinux(t *testing.T) {
	vars := map[string]string{}
	owner := ""
	writable := true
	env := Env{
		GOOS: "linux", GOARCH: "amd64", Exe: "/usr/bin/lowquery",
		Getenv:   func(k string) string { return vars[k] },
		Writable: func(string) bool { return writable },
		Owns: func(program, flag, path string) bool {
			return program+" "+flag == owner && path == "/usr/bin/lowquery"
		},
	}

	vars["APPIMAGE"] = "/home/u/Apps/LowQuery.AppImage"
	if p := Detect(env); p.Channel != "appimage" || !p.CanInstall || target(p) != "linux-x86_64-appimage" || p.Path != vars["APPIMAGE"] {
		t.Fatalf("appimage: %+v", p)
	}
	writable = false
	if p := Detect(env); p.Channel != "appimage" || p.CanInstall {
		t.Fatalf("read-only appimage: %+v", p)
	}
	delete(vars, "APPIMAGE")

	owner = "dpkg-query -S"
	if p := Detect(env); p.Channel != "deb" || !p.CanInstall || target(p) != "linux-x86_64-deb" {
		t.Fatalf("deb: %+v", p)
	}
	owner = "rpm -qf"
	if p := Detect(env); p.Channel != "rpm" || !p.CanInstall || target(p) != "linux-x86_64-rpm" {
		t.Fatalf("rpm: %+v", p)
	}
	env.GOARCH = "arm64"
	if p := Detect(env); target(p) != "linux-aarch64-rpm" {
		t.Fatalf("arm64 rpm: %+v", p)
	}
	// Installed by another package manager (pacman).
	owner = ""
	if p := Detect(env); p.Channel != "package" || p.CanInstall || p.Target != nil {
		t.Fatalf("package: %+v", p)
	}
	env.Exe = "/home/u/bin/lowquery"
	if p := Detect(env); p.Channel != "portable" || p.CanInstall {
		t.Fatalf("portable: %+v", p)
	}
}

func TestDirWritable(t *testing.T) {
	dir := t.TempDir()
	if !dirWritable(dir) {
		t.Fatal("temp dir not writable")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("probe file left behind")
	}
	if dirWritable(filepath.Join(dir, "missing")) {
		t.Fatal("missing dir writable")
	}
}
