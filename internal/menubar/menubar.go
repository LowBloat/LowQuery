// Package menubar turns the toolkit-independent menu bar of package app
// (app.MenuNode) into a Wails application menu. Only macOS uses it; the code
// builds on every OS so it is compiled and tested everywhere.
package menubar

import (
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/LowBloat/LowQuery/internal/app"
)

// roles maps the standard items to Wails roles, which macOS implements
// through the responder chain (copy:, hide:, terminate:, ...).
var roles = map[app.MenuRole]application.Role{
	app.RoleServices:        application.ServicesMenu,
	app.RoleHide:            application.Hide,
	app.RoleHideOthers:      application.HideOthers,
	app.RoleShowAll:         application.ShowAll,
	app.RoleQuit:            application.Quit,
	app.RoleUndo:            application.Undo,
	app.RoleRedo:            application.Redo,
	app.RoleCut:             application.Cut,
	app.RoleCopy:            application.Copy,
	app.RolePaste:           application.Paste,
	app.RoleSelectAll:       application.SelectAll,
	app.RoleMinimise:        application.Minimise,
	app.RoleZoom:            application.Zoom,
	app.RoleFullscreen:      application.ToggleFullscreen,
	app.RoleBringAllToFront: application.BringAllToFront,
}

// Build makes the Wails menu for nodes; choosing an item calls onClick with
// its id.
func Build(nodes []app.MenuNode, onClick func(id string)) *application.Menu {
	menu := application.NewMenu()
	add(menu, nodes, onClick)
	return menu
}

func add(menu *application.Menu, nodes []app.MenuNode, onClick func(id string)) {
	for _, n := range nodes {
		switch n.Kind {
		case app.MenuSeparatorKind:
			menu.AddSeparator()
		case app.MenuSubmenuKind:
			add(menu.AddSubmenu(n.Label), n.Children, onClick)
		case app.MenuRoleKind:
			if role, ok := roles[n.Role]; ok {
				menu.AddRole(role)
			}
		case app.MenuItemKind, app.MenuCheckboxKind:
			var item *application.MenuItem
			if n.Kind == app.MenuCheckboxKind {
				item = menu.AddCheckbox(n.Label, n.Checked)
			} else {
				item = menu.Add(n.Label)
			}
			item.SetEnabled(!n.Disabled)
			// BuildMenuBar keeps only accelerators Wails parses.
			if n.Accelerator != "" {
				item.SetAccelerator(n.Accelerator)
			}
			id := n.ID
			item.OnClick(func(*application.Context) { onClick(id) })
		}
	}
}

// Bar replaces the application menu each time the interface describes it.
type Bar struct {
	mu      sync.Mutex
	set     func(*application.Menu)
	onClick func(id string)
	// The menu on screen and the one before it. The one before is released
	// on the next change rather than at once, so a click already on its way
	// from the replaced menu still finds its item.
	current, previous *application.Menu
}

// New returns a Bar that installs menus with set (the Wails
// Menu.SetApplicationMenu) and reports clicks to onClick.
func New(set func(*application.Menu), onClick func(id string)) *Bar {
	return &Bar{set: set, onClick: onClick}
}

// Set replaces the menu bar with nodes.
func (b *Bar) Set(nodes []app.MenuNode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	menu := Build(nodes, b.onClick)
	b.set(menu)
	if old := b.previous; old != nil {
		// Releasing native items belongs on the main thread.
		application.InvokeAsync(old.Destroy)
	}
	b.previous, b.current = b.current, menu
}
