package app

import "context"

// updateCommands adds the self-update commands.
func (a *App) updateCommands(m map[string]handler) {
	// Self-update arrives with the installers; until then this build only
	// learns about new versions.
	m["update_policy"] = command(func(ctx context.Context, _ none) (map[string]any, error) {
		return map[string]any{"channel": "portable", "canInstall": false, "target": nil}, nil
	})
	m["update_check"] = command(func(ctx context.Context, _ none) (*availableUpdate, error) {
		return a.checkUpdate(ctx)
	})
}
