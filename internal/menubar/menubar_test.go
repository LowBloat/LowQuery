package menubar

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/LowBloat/LowQuery/internal/app"
)

// Every standard item BuildMenuBar uses has a Wails role.
func TestRolesCovered(t *testing.T) {
	var walk func([]app.MenuNode)
	walk = func(nodes []app.MenuNode) {
		for _, n := range nodes {
			if n.Kind == app.MenuRoleKind {
				if _, ok := roles[n.Role]; !ok {
					t.Errorf("no Wails role for %q", n.Role)
				}
			}
			walk(n.Children)
		}
	}
	walk(app.BuildMenuBar("LowQuery", app.MenuBarDescription{About: app.MenuEntryDescription{ID: "about"}}))
}

// Role items need a running Wails app (their labels use its name), so the
// build is checked on the app's own menus.
func TestBuild(t *testing.T) {
	checked := true
	bar := app.BuildMenuBar("LowQuery", app.MenuBarDescription{Menus: []app.MenuDescription{
		{Label: "Query", Entries: []app.MenuEntryDescription{
			{ID: "q/run", Label: "Run statement", Accelerator: "CmdOrCtrl+Enter"},
			{ID: "q/stop", Label: "Stop", Disabled: true},
			{Separator: true},
			{ID: "q/auto", Label: "Auto-commit", Checked: &checked},
		}},
	}})
	var own []app.MenuNode
	for _, n := range bar {
		if n.Label == "Query" {
			own = append(own, n)
		}
	}
	menu := Build(own, func(string) {})

	query := menu.ItemAt(0)
	if query == nil || !query.IsSubmenu() || query.Label() != "Query" {
		t.Fatalf("first item %+v", query)
	}
	sub := query.GetSubmenu()
	run, stop, sep, auto := sub.ItemAt(0), sub.ItemAt(1), sub.ItemAt(2), sub.ItemAt(3)
	if run.Label() != "Run statement" || !run.Enabled() || run.IsCheckbox() || run.GetAccelerator() == "" {
		t.Errorf("run: %q enabled=%v accelerator=%q", run.Label(), run.Enabled(), run.GetAccelerator())
	}
	if stop.Enabled() || stop.GetAccelerator() != "" {
		t.Errorf("stop: enabled=%v", stop.Enabled())
	}
	if !sep.IsSeparator() {
		t.Error("third item is not a separator")
	}
	if !auto.IsCheckbox() || !auto.Checked() || !auto.Enabled() {
		t.Errorf("auto-commit: checkbox=%v checked=%v", auto.IsCheckbox(), auto.Checked())
	}
	if sub.ItemAt(4) != nil {
		t.Error("extra items")
	}
}

func TestBarKeepsOnePreviousMenu(t *testing.T) {
	var installed []*application.Menu
	b := New(func(m *application.Menu) { installed = append(installed, m) }, func(string) {})
	nodes := []app.MenuNode{{Kind: app.MenuSubmenuKind, Label: "File", Children: []app.MenuNode{{Kind: app.MenuItemKind, ID: "x", Label: "X"}}}}
	b.Set(nodes)
	b.Set(nodes)
	if len(installed) != 2 || installed[0] == installed[1] {
		t.Fatalf("installed %d menus", len(installed))
	}
	if b.current != installed[1] || b.previous != installed[0] {
		t.Error("current and previous menus not kept")
	}
}
