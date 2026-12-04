package app

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func labels(nodes []MenuNode) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		switch n.Kind {
		case MenuSeparatorKind:
			out[i] = "-"
		case MenuRoleKind:
			out[i] = "role:" + string(n.Role)
		default:
			out[i] = n.Label
		}
	}
	return out
}

// The description the interface sends (src/lib/app-menu.ts).
const description = `{
	"about": {"id": "about", "label": "About LowQuery"},
	"menus": [
		{"label": "File", "entries": [
			{"separator": true},
			{"id": "file/New query", "label": "New query", "accelerator": "CmdOrCtrl+T"},
			{"separator": true},
			{"separator": true},
			{"id": "file/Close tab", "label": "Close tab", "accelerator": "CmdOrCtrl+W", "disabled": true},
			{"id": "file/Bad", "label": "Bad", "accelerator": "Hyper+K"},
			{"id": "", "label": "No id"},
			{"separator": true}
		]},
		{"label": "Query", "entries": [
			{"id": "query/Run script", "label": "Run script", "accelerator": "F5"},
			{"id": "query/Run statement", "label": "Run statement", "accelerator": "CmdOrCtrl+Enter"},
			{"id": "query/Auto-commit", "label": "Auto-commit", "checked": true, "disabled": true},
			{"id": "query/Off", "label": "Off", "checked": false}
		]},
		{"label": "", "entries": []}
	]
}`

func TestBuildMenuBar(t *testing.T) {
	var d MenuBarDescription
	if err := json.Unmarshal([]byte(description), &d); err != nil {
		t.Fatal(err)
	}
	bar := BuildMenuBar("LowQuery", d)
	if got, want := labels(bar), []string{"LowQuery", "Edit", "File", "Query", "Window"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("menus %q, want %q", got, want)
	}
	for _, m := range bar {
		if m.Kind != MenuSubmenuKind {
			t.Errorf("%s is not a submenu", m.Label)
		}
	}
	if got, want := labels(bar[0].Children), []string{"About LowQuery", "-", "role:services", "-", "role:hide", "role:hideOthers", "role:showAll", "-", "role:quit"}; !reflect.DeepEqual(got, want) {
		t.Errorf("app menu %q, want %q", got, want)
	}
	if bar[0].Children[0].ID != "about" {
		t.Errorf("about id %q", bar[0].Children[0].ID)
	}
	if got, want := labels(bar[1].Children), []string{"role:undo", "role:redo", "-", "role:cut", "role:copy", "role:paste", "role:selectAll"}; !reflect.DeepEqual(got, want) {
		t.Errorf("edit menu %q, want %q", got, want)
	}
	if got, want := labels(bar[4].Children), []string{"role:minimise", "role:zoom", "role:fullscreen", "-", "role:bringAllToFront"}; !reflect.DeepEqual(got, want) {
		t.Errorf("window menu %q, want %q", got, want)
	}

	file := bar[2].Children
	wantFile := []MenuNode{
		{Kind: MenuItemKind, ID: "file/New query", Label: "New query", Accelerator: "CmdOrCtrl+T"},
		separatorNode,
		{Kind: MenuItemKind, ID: "file/Close tab", Label: "Close tab", Accelerator: "CmdOrCtrl+W", Disabled: true},
		// An accelerator Wails cannot parse is dropped, not the item.
		{Kind: MenuItemKind, ID: "file/Bad", Label: "Bad"},
	}
	if !reflect.DeepEqual(file, wantFile) {
		t.Errorf("file menu\n%+v\nwant\n%+v", file, wantFile)
	}
	query := bar[3].Children
	wantQuery := []MenuNode{
		{Kind: MenuItemKind, ID: "query/Run script", Label: "Run script", Accelerator: "F5"},
		{Kind: MenuItemKind, ID: "query/Run statement", Label: "Run statement", Accelerator: "CmdOrCtrl+Enter"},
		{Kind: MenuCheckboxKind, ID: "query/Auto-commit", Label: "Auto-commit", Checked: true, Disabled: true},
		{Kind: MenuCheckboxKind, ID: "query/Off", Label: "Off"},
	}
	if !reflect.DeepEqual(query, wantQuery) {
		t.Errorf("query menu\n%+v\nwant\n%+v", query, wantQuery)
	}
}

func TestBuildMenuBarWithoutAbout(t *testing.T) {
	bar := BuildMenuBar("LowQuery", MenuBarDescription{})
	if got := labels(bar[0].Children)[0]; got != "role:services" {
		t.Errorf("first app menu item %q", got)
	}
	if len(bar) != 3 {
		t.Errorf("%d menus", len(bar))
	}
}

func TestValidAccelerator(t *testing.T) {
	for s, want := range map[string]bool{
		"CmdOrCtrl+T":           true,
		"CmdOrCtrl+Shift+Enter": true,
		"F5":                    true,
		"F35":                   true,
		"F36":                   false,
		"F0":                    false,
		"f":                     true,
		"Alt+Page Up":           true,
		"Ctrl+Plus":             true,
		"CmdOrCtrl+":            false,
		"Hyper+K":               false,
		"PageUp":                false,
		"":                      false,
	} {
		if got := ValidAccelerator(s); got != want {
			t.Errorf("%q: %v, want %v", s, got, want)
		}
	}
}

func TestSetAppMenuCommand(t *testing.T) {
	a := New("test", nil)
	var got []MenuNode
	a.SetMenuBar(func(nodes []MenuNode) { got = nodes })
	defer a.SetMenuBar(nil)
	h := a.commands()["set_app_menu"]
	if _, err := h(context.Background(), json.RawMessage(description)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[3].Label != "Query" {
		t.Fatalf("menu bar %q", labels(got))
	}
	// Without a menu bar (Windows, Linux) the command does nothing.
	a.SetMenuBar(nil)
	if _, err := h(context.Background(), json.RawMessage(description)); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyStorageCommand(t *testing.T) {
	// Point every OS's lookup at an empty folder: no old install, {}.
	empty := t.TempDir()
	t.Setenv("LOCALAPPDATA", empty)
	t.Setenv("HOME", empty)
	t.Setenv("USERPROFILE", empty)
	t.Setenv("XDG_DATA_HOME", empty)
	out, err := New("test", nil).commands()["legacy_storage"](context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if string(b) != "{}" {
		t.Fatalf("got %s", b)
	}
}
