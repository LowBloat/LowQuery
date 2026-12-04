package app

import (
	"context"

	"github.com/LowBloat/LowQuery/internal/legacystore"
)

// desktopCommands adds commands for the desktop shell: the macOS menu bar
// and the editor drafts kept by the previous (Tauri) builds.
func (a *App) desktopCommands(m map[string]handler) {
	// set_app_menu {about: {id, label}, menus: [{label, entries: [{id, label,
	// accelerator?, disabled?, checked?} | {separator: true}]}]} replaces the
	// macOS menu bar; clicks come back as the app-menu event, {id}. Does
	// nothing on Windows and Linux.
	m["set_app_menu"] = command(func(ctx context.Context, d MenuBarDescription) (any, error) {
		a.applyMenuBar(d)
		return nil, nil
	})
	// legacy_storage returns {key: value} for the localStorage entries the
	// Tauri builds kept (drafts, export preferences, sidebar width), {} when
	// there are none. It never fails.
	m["legacy_storage"] = command(func(ctx context.Context, _ none) (map[string]string, error) {
		return legacystore.Read(), nil
	})
}
