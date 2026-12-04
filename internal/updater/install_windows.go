package updater

import (
	"fmt"
	"path/filepath"

	"golang.org/x/sys/windows"
)

const installerFormat = "windows"

// SetupArgs are what the Tauri updater passes the NSIS setup in passive
// mode: progress only (/P), an update of the existing install (/UPDATE) and
// a restart of the app when done (/R).
const SetupArgs = "/P /UPDATE /R"

// install starts the setup through the shell, so a setup that needs
// elevation gets the UAC prompt. The caller quits so it can replace files.
func install(pkg *Package, policy Policy) error {
	if policy.Channel != "installer" {
		return ErrCannotInstall
	}
	verb, _ := windows.UTF16PtrFromString("open")
	file, err := windows.UTF16PtrFromString(pkg.Path)
	if err != nil {
		return err
	}
	args, _ := windows.UTF16PtrFromString(SetupArgs)
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(pkg.Path))
	if err := windows.ShellExecute(0, verb, file, args, dir, windows.SW_SHOWNORMAL); err != nil {
		return fmt.Errorf("could not start the setup: %w", err)
	}
	return nil
}

func relaunch(Policy) error { return nil }
