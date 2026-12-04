package app

import (
	"context"

	"github.com/LowBloat/LowQuery/internal/aisetup"
	"github.com/LowBloat/LowQuery/internal/importers"
)

// integrationCommands adds the commands that deal with other tools:
// importing their connections and connecting AI clients to `lowquery mcp`.
func (a *App) integrationCommands(m map[string]handler) {
	m["import_detect"] = command(func(ctx context.Context, _ none) ([]importers.ImportSource, error) {
		return importers.Detect(), nil
	})
	// Reads one tool file and lists what can be imported (without passwords).
	m["import_preview"] = command(func(ctx context.Context, p struct {
		Tool importers.ImportTool `json:"tool"`
		Path string               `json:"path"`
	}) (*importers.ImportPreview, error) {
		return importers.Preview(p.Tool, p.Path)
	})
	m["import_apply"] = command(func(ctx context.Context, p struct {
		Tool          importers.ImportTool `json:"tool"`
		Path          string               `json:"path"`
		Keys          []string             `json:"keys"`
		WithPasswords bool                 `json:"withPasswords"`
	}) (*importers.ImportResult, error) {
		return importers.Apply(a.profiles, p.Tool, p.Path, p.Keys, p.WithPasswords)
	})
	m["ai_setup"] = command(func(ctx context.Context, _ none) (*aisetup.AiSetup, error) {
		return aisetup.Setup()
	})
	m["ai_connect_client"] = command(func(ctx context.Context, p struct {
		ID string `json:"id"`
	}) (string, error) {
		return aisetup.ConnectClient(p.ID)
	})
}
