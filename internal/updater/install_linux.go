package updater

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

const installerFormat = ""

// install replaces a writable AppImage, or hands a .deb/.rpm to dpkg/rpm
// through pkexec, which asks for the administrator password.
func install(pkg *Package, policy Policy) error {
	switch policy.Channel {
	case "appimage":
		return replaceFile(policy.Path, pkg.Path)
	case "deb":
		return pkexec("dpkg", "-i", pkg.Path)
	case "rpm":
		return pkexec("rpm", "-U", pkg.Path)
	}
	return ErrCannotInstall
}

func pkexec(program, flag, file string) error {
	cmd := exec.Command("pkexec", program, flag, file)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && (exit.ExitCode() == 126 || exit.ExitCode() == 127) {
			return fmt.Errorf("the update needs the administrator password, which was not given")
		}
		return fmt.Errorf("%s could not install the update: %v\n%s", program, err, out)
	}
	return nil
}

// relaunch starts the updated AppImage or executable in its own session;
// the caller then quits.
func relaunch(policy Policy) error {
	cmd := exec.Command(policy.Path)
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
