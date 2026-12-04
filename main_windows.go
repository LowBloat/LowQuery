package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Start Menu shortcut the setup creates carries this ID, as the Tauri
// builds' did, so a window started by the setup or at login groups with a
// pinned shortcut.
const appUserModelID = "dev.lowbloat.lowquery"

func init() {
	id, err := windows.UTF16PtrFromString(appUserModelID)
	if err != nil {
		return
	}
	proc := windows.NewLazySystemDLL("shell32.dll").NewProc("SetCurrentProcessExplicitAppUserModelID")
	if proc.Find() == nil {
		_, _, _ = proc.Call(uintptr(unsafe.Pointer(id)))
	}
}
