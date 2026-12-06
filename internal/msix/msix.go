// Package msix tells whether LowQuery runs from its MSIX package (the
// Microsoft Store build) and where that package's execution alias is.
package msix

import (
	"os"
	"path/filepath"
)

// Alias is the app execution alias the package declares
// (packaging/windows/msix/AppxManifest.xml).
const Alias = "lowquery.exe"

// AliasPath is where Windows puts the execution alias of packaged apps:
// %LOCALAPPDATA%\Microsoft\WindowsApps\lowquery.exe. Unlike the package
// folder, which changes with every version, it stays the same.
func AliasPath() string {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		return ""
	}
	return filepath.Join(local, "Microsoft", "WindowsApps", Alias)
}
