//go:build !windows && !darwin && !linux

package updater

const installerFormat = ""

func install(*Package, Policy) error { return ErrCannotInstall }

func relaunch(Policy) error { return ErrCannotInstall }
