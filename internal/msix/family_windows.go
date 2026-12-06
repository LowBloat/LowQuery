package msix

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var getCurrentPackageFamilyName = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetCurrentPackageFamilyName")

const errInsufficientBuffer = 122

// FamilyName is the package family name of this process, such as
// LowBloat.LowQuery_xxxxxxxxxxxxx, or "" outside a package.
func FamilyName() string {
	if getCurrentPackageFamilyName.Find() != nil {
		return ""
	}
	var n uint32
	// Outside a package this returns APPMODEL_ERROR_NO_PACKAGE (15700).
	r, _, _ := getCurrentPackageFamilyName.Call(uintptr(unsafe.Pointer(&n)), 0)
	if r != errInsufficientBuffer || n == 0 {
		return ""
	}
	buf := make([]uint16, n)
	r, _, _ = getCurrentPackageFamilyName.Call(uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&buf[0])))
	if r != 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}
