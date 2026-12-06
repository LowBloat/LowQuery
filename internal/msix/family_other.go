//go:build !windows

package msix

// FamilyName is "" outside Windows: only Windows has MSIX packages.
func FamilyName() string { return "" }
