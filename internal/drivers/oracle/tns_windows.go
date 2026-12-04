//go:build windows

package oracle

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

type registryHome struct {
	dir, label, origin string
}

// registryHomes lists the Oracle homes registered by Windows installers
// (HKLM\SOFTWARE\ORACLE\KEY_*).
func registryHomes() []registryHome {
	var out []registryHome
	for _, root := range []string{`SOFTWARE\ORACLE`, `SOFTWARE\WOW6432Node\ORACLE`} {
		oracle, err := registry.OpenKey(registry.LOCAL_MACHINE, root, registry.READ)
		if err != nil {
			continue
		}
		if dir, _, err := oracle.GetStringValue("TNS_ADMIN"); err == nil {
			out = append(out, registryHome{dir: dir, label: dir, origin: "Windows registry"})
		}
		names, _ := oracle.ReadSubKeyNames(-1)
		for _, name := range names {
			if !strings.HasPrefix(strings.ToUpper(name), "KEY_") {
				continue
			}
			key, err := registry.OpenKey(oracle, name, registry.READ)
			if err != nil {
				continue
			}
			homeName, _, err := key.GetStringValue("ORACLE_HOME_NAME")
			if err != nil {
				homeName = name[len("KEY_"):]
			}
			if dir, _, err := key.GetStringValue("TNS_ADMIN"); err == nil {
				out = append(out, registryHome{dir: dir, label: homeName, origin: "Windows registry"})
			}
			if home, _, err := key.GetStringValue("ORACLE_HOME"); err == nil {
				out = append(out, registryHome{
					dir:    filepath.Join(home, "network", "admin"),
					label:  homeName,
					origin: "Oracle home",
				})
			}
			key.Close()
		}
		oracle.Close()
	}
	return out
}
