package app

import (
	"log"
	"strconv"
	"strings"
	"unicode"
)

// The macOS menu bar. The interface describes its menus (set_app_menu) and
// sends the description again whenever their state changes; the shell
// replaces the native menu bar with the MenuNode tree BuildMenuBar makes and
// reports clicks as MenuEvent with the entry's id. Windows and Linux keep the
// menus the page draws in its title bar, and have no menu bar to set.

// MenuEvent is emitted with a MenuClick when an entry of the menu bar is
// chosen.
const MenuEvent = "app-menu"

// MenuClick is the payload of MenuEvent.
type MenuClick struct {
	ID string `json:"id"`
}

// MenuBarDescription is what set_app_menu receives: the About item and the
// app's own menus, which go between the standard Edit and Window menus.
type MenuBarDescription struct {
	About MenuEntryDescription `json:"about"`
	Menus []MenuDescription    `json:"menus"`
}

type MenuDescription struct {
	Label   string                 `json:"label"`
	Entries []MenuEntryDescription `json:"entries"`
}

// MenuEntryDescription is an item, a check box (Checked set) or a separator.
type MenuEntryDescription struct {
	Separator bool   `json:"separator,omitempty"`
	ID        string `json:"id,omitempty"`
	Label     string `json:"label,omitempty"`
	// Accelerator in Wails notation: "CmdOrCtrl+Shift+Enter", "F5".
	Accelerator string `json:"accelerator,omitempty"`
	Disabled    bool   `json:"disabled,omitempty"`
	Checked     *bool  `json:"checked,omitempty"`
}

type MenuKind int

const (
	MenuItemKind MenuKind = iota
	MenuCheckboxKind
	MenuSeparatorKind
	MenuSubmenuKind
	// MenuRoleKind is a standard item the system implements (Copy, Hide,
	// Quit, ...).
	MenuRoleKind
)

// MenuRole names a standard item of the macOS menu bar.
type MenuRole string

const (
	RoleServices        MenuRole = "services"
	RoleHide            MenuRole = "hide"
	RoleHideOthers      MenuRole = "hideOthers"
	RoleShowAll         MenuRole = "showAll"
	RoleQuit            MenuRole = "quit"
	RoleUndo            MenuRole = "undo"
	RoleRedo            MenuRole = "redo"
	RoleCut             MenuRole = "cut"
	RoleCopy            MenuRole = "copy"
	RolePaste           MenuRole = "paste"
	RoleSelectAll       MenuRole = "selectAll"
	RoleMinimise        MenuRole = "minimise"
	RoleZoom            MenuRole = "zoom"
	RoleFullscreen      MenuRole = "fullscreen"
	RoleBringAllToFront MenuRole = "bringAllToFront"
)

// MenuNode is one entry of the native menu bar, independent of the toolkit.
type MenuNode struct {
	Kind        MenuKind
	Role        MenuRole
	ID          string
	Label       string
	Accelerator string
	Disabled    bool
	Checked     bool
	Children    []MenuNode
}

func roleNode(r MenuRole) MenuNode { return MenuNode{Kind: MenuRoleKind, Role: r} }

var separatorNode = MenuNode{Kind: MenuSeparatorKind}

// BuildMenuBar makes the macOS menu bar: the application menu (About,
// Services, Hide, Quit), the standard Edit menu, so Command+C and friends
// keep working in text fields, the described menus, and the standard Window
// menu.
func BuildMenuBar(appName string, d MenuBarDescription) []MenuNode {
	var appMenu []MenuNode
	if d.About.ID != "" {
		label := d.About.Label
		if label == "" {
			label = "About " + appName
		}
		appMenu = append(appMenu, MenuNode{Kind: MenuItemKind, ID: d.About.ID, Label: label}, separatorNode)
	}
	appMenu = append(appMenu,
		roleNode(RoleServices), separatorNode,
		roleNode(RoleHide), roleNode(RoleHideOthers), roleNode(RoleShowAll), separatorNode,
		roleNode(RoleQuit))

	bar := []MenuNode{
		{Kind: MenuSubmenuKind, Label: appName, Children: appMenu},
		{Kind: MenuSubmenuKind, Label: "Edit", Children: []MenuNode{
			roleNode(RoleUndo), roleNode(RoleRedo), separatorNode,
			roleNode(RoleCut), roleNode(RoleCopy), roleNode(RolePaste), roleNode(RoleSelectAll),
		}},
	}
	for _, m := range d.Menus {
		if strings.TrimSpace(m.Label) == "" {
			continue
		}
		bar = append(bar, MenuNode{Kind: MenuSubmenuKind, Label: m.Label, Children: menuEntries(m.Entries)})
	}
	return append(bar, MenuNode{Kind: MenuSubmenuKind, Label: "Window", Children: []MenuNode{
		roleNode(RoleMinimise), roleNode(RoleZoom), roleNode(RoleFullscreen), separatorNode,
		roleNode(RoleBringAllToFront),
	}})
}

// menuEntries translates described entries, dropping those without an id
// or label and separators at the edges or next to each other.
func menuEntries(entries []MenuEntryDescription) []MenuNode {
	out := []MenuNode{}
	for _, e := range entries {
		if e.Separator {
			if len(out) > 0 && out[len(out)-1].Kind != MenuSeparatorKind {
				out = append(out, separatorNode)
			}
			continue
		}
		if e.ID == "" || e.Label == "" {
			continue
		}
		n := MenuNode{Kind: MenuItemKind, ID: e.ID, Label: e.Label, Disabled: e.Disabled}
		if e.Checked != nil {
			n.Kind = MenuCheckboxKind
			n.Checked = *e.Checked
		}
		if e.Accelerator != "" {
			if ValidAccelerator(e.Accelerator) {
				n.Accelerator = e.Accelerator
			} else {
				log.Printf("menu %q: ignoring invalid accelerator %q", e.Label, e.Accelerator)
			}
		}
		out = append(out, n)
	}
	for len(out) > 0 && out[len(out)-1].Kind == MenuSeparatorKind {
		out = out[:len(out)-1]
	}
	return out
}

// Modifiers and named keys Wails accepts in an accelerator
// (pkg/application/keys.go); it reports any other as an error.
var (
	acceleratorModifiers = map[string]bool{
		"cmdorctrl": true, "cmd": true, "command": true, "ctrl": true,
		"optionoralt": true, "alt": true, "option": true, "shift": true, "super": true,
	}
	acceleratorKeys = map[string]bool{
		"plus": true, "backspace": true, "tab": true, "return": true, "enter": true,
		"escape": true, "left": true, "right": true, "up": true, "down": true,
		"space": true, "delete": true, "forward delete": true, "home": true,
		"end": true, "page up": true, "page down": true, "numlock": true,
	}
)

// ValidAccelerator reports whether Wails can parse s: modifiers joined by
// "+", then a named key, a function key F1-F35 or one printable character.
func ValidAccelerator(s string) bool {
	parts := strings.Split(s, "+")
	for _, m := range parts[:len(parts)-1] {
		if !acceleratorModifiers[strings.ToLower(m)] {
			return false
		}
	}
	key := strings.ToLower(parts[len(parts)-1])
	if acceleratorKeys[key] {
		return true
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(key, "f")); err == nil && strings.HasPrefix(key, "f") && n >= 1 && n <= 35 && !strings.HasPrefix(key, "f0") {
		return true
	}
	return len(key) == 1 && unicode.IsPrint(rune(key[0]))
}

// SetMenuBar connects the function that replaces the native menu bar. main.go
// sets it on macOS; elsewhere it stays nil and set_app_menu does nothing.
func (a *App) SetMenuBar(set func([]MenuNode)) {
	a.menuMu.Lock()
	a.menuBar = set
	a.menuMu.Unlock()
}

func (a *App) applyMenuBar(d MenuBarDescription) {
	a.menuMu.Lock()
	set := a.menuBar
	a.menuMu.Unlock()
	if set != nil {
		set(BuildMenuBar("LowQuery", d))
	}
}
