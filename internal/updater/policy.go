package updater

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/LowBloat/LowQuery/internal/msix"
)

// Policy says whether this copy can update itself, as the Tauri builds
// decided it. Installs from the Windows setup, macOS app bundles in a writable
// folder, writable AppImages and .deb/.rpm installs download the signed
// update, install it and restart; others (the Arch package, portable copies)
// are only told a new version exists. The Microsoft Store updates its own
// copies (channel store).
type Policy struct {
	// installer, appimage, deb, rpm, package, portable or store.
	Channel    string `json:"channel"`
	CanInstall bool   `json:"canInstall"`
	// Target is the manifest key when the default one does not apply.
	Target *string `json:"target"`

	// Path is what an install replaces or restarts: the install folder
	// (Windows), the .app bundle (macOS), the AppImage, or the executable.
	Path string `json:"-"`
}

// Env is what Detect looks at; tests replace its functions.
type Env struct {
	GOOS   string
	GOARCH string
	// Exe is the running executable.
	Exe    string
	Getenv func(string) string
	// Writable reports whether files can be created in dir.
	Writable func(dir string) bool
	// InstallLocations are the folders the Windows setup registered
	// (HKCU, then HKLM, Uninstall\LowQuery\InstallLocation).
	InstallLocations func() []string
	// Owns reports whether the package manager behind program (dpkg-query
	// -S, rpm -qf) installed path.
	Owns func(program, flag, path string) bool
	// Package is the MSIX package family this process runs from, or "".
	Package func() string
}

// CurrentEnv is the Env of this process.
func CurrentEnv() Env {
	exe, err := os.Executable()
	if err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
	}
	return Env{
		GOOS:             runtime.GOOS,
		GOARCH:           runtime.GOARCH,
		Exe:              exe,
		Getenv:           os.Getenv,
		Writable:         dirWritable,
		InstallLocations: registeredInstallLocations,
		Owns:             ownedBy,
		Package:          msix.FamilyName,
	}
}

// DetectCurrent is Detect for this process.
func DetectCurrent() Policy { return Detect(CurrentEnv()) }

// Detect works out the update policy of the copy env describes.
func Detect(env Env) Policy {
	portable := Policy{Channel: "portable", Path: env.Exe}
	if env.Exe == "" {
		return portable
	}
	switch env.GOOS {
	case "windows":
		return detectWindows(env)
	case "darwin":
		return detectMac(env)
	case "linux":
		return detectLinux(env)
	}
	return portable
}

// detectWindows: an install by the setup is the folder it registered under
// Uninstall\LowQuery, holding the executable and uninstall.exe. That is the
// Tauri NSIS layout (%LOCALAPPDATA%\LowQuery by default), which the Go setup
// keeps.
func detectWindows(env Env) Policy {
	if env.Package != nil && env.Package() != "" {
		return Policy{Channel: "store", Path: env.Exe}
	}
	dir := filepath.Dir(env.Exe)
	portable := Policy{Channel: "portable", Path: env.Exe}
	if !fileExists(filepath.Join(dir, "uninstall.exe")) || env.InstallLocations == nil {
		return portable
	}
	for _, loc := range env.InstallLocations() {
		loc = strings.Trim(strings.TrimSpace(loc), `"`)
		if loc != "" && strings.EqualFold(filepath.Clean(loc), filepath.Clean(dir)) {
			return Policy{Channel: "installer", CanInstall: true, Path: dir}
		}
	}
	return portable
}

// detectMac: the executable must sit in Foo.app/Contents/MacOS, and the
// folder holding the bundle must be writable to swap it for the new one.
func detectMac(env Env) Policy {
	bundle := appBundle(env.Exe)
	if bundle == "" {
		return Policy{Channel: "portable", Path: env.Exe}
	}
	writable := env.Writable != nil && env.Writable(filepath.Dir(bundle))
	return Policy{Channel: "installer", CanInstall: writable, Path: bundle}
}

// appBundle is the .app bundle holding exe, or "".
func appBundle(exe string) string {
	macos := filepath.Dir(exe)
	contents := filepath.Dir(macos)
	bundle := filepath.Dir(contents)
	if filepath.Base(macos) != "MacOS" || filepath.Base(contents) != "Contents" ||
		!strings.HasSuffix(strings.ToLower(bundle), ".app") {
		return ""
	}
	return bundle
}

func detectLinux(env Env) Policy {
	arch := targetArch(env.GOARCH)
	if appimage := env.Getenv("APPIMAGE"); appimage != "" {
		writable := env.Writable != nil && env.Writable(filepath.Dir(appimage))
		return Policy{Channel: "appimage", CanInstall: writable, Target: ptr(fmt.Sprintf("linux-%s-appimage", arch)), Path: appimage}
	}
	if env.Owns != nil {
		for _, pm := range []struct{ channel, program, flag string }{
			{"deb", "dpkg-query", "-S"},
			{"rpm", "rpm", "-qf"},
		} {
			if env.Owns(pm.program, pm.flag, env.Exe) {
				return Policy{Channel: pm.channel, CanInstall: true, Target: ptr(fmt.Sprintf("linux-%s-%s", arch, pm.channel)), Path: env.Exe}
			}
		}
	}
	if strings.HasPrefix(env.Exe, "/usr/") || strings.HasPrefix(env.Exe, "/opt/") {
		return Policy{Channel: "package", Path: env.Exe}
	}
	return Policy{Channel: "portable", Path: env.Exe}
}

func ptr(s string) *string { return &s }

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// dirWritable creates and removes a probe file in dir.
func dirWritable(dir string) bool {
	probe := filepath.Join(dir, fmt.Sprintf(".lowquery-update-check-%d", os.Getpid()))
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	f.Close()
	_ = os.Remove(probe)
	return true
}

// ownedBy runs `program flag path` (dpkg-query -S, rpm -qf), which succeeds
// when a package installed path.
func ownedBy(program, flag, path string) bool {
	if _, err := exec.LookPath(program); err != nil {
		return false
	}
	return exec.Command(program, flag, path).Run() == nil
}
