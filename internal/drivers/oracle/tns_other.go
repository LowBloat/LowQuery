//go:build !windows

package oracle

type registryHome struct {
	dir, label, origin string
}

// registryHomes is empty outside Windows: Oracle homes are only registered
// in the Windows registry.
func registryHomes() []registryHome { return nil }
