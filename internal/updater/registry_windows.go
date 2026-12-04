package updater

import "golang.org/x/sys/windows/registry"

const uninstallKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\LowQuery`

// registeredInstallLocations reads InstallLocation of the setup's uninstall
// entry, per user first, then per machine. Read only.
func registeredInstallLocations() []string {
	var out []string
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		k, err := registry.OpenKey(root, uninstallKey, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		if v, _, err := k.GetStringValue("InstallLocation"); err == nil && v != "" {
			out = append(out, v)
		}
		k.Close()
	}
	return out
}
