package msix

import (
	"path/filepath"
	"testing"
)

// Tests run unpackaged.
func TestFamilyNameOutsideAPackage(t *testing.T) {
	if name := FamilyName(); name != "" {
		t.Fatalf("FamilyName() = %q outside a package", name)
	}
}

func TestAliasPath(t *testing.T) {
	t.Setenv("LOCALAPPDATA", filepath.Join("C:", "Users", "u", "AppData", "Local"))
	want := filepath.Join("C:", "Users", "u", "AppData", "Local", "Microsoft", "WindowsApps", "lowquery.exe")
	if got := AliasPath(); got != want {
		t.Fatalf("AliasPath() = %q, want %q", got, want)
	}
	t.Setenv("LOCALAPPDATA", "")
	if got := AliasPath(); got != "" {
		t.Fatalf("AliasPath() without LOCALAPPDATA = %q", got)
	}
}
