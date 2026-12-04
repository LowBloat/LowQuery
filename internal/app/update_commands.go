package app

import (
	"context"

	"github.com/LowBloat/LowQuery/internal/updater"
)

// updateCommands adds the self-update commands:
//
//	update_policy                -> {channel, canInstall, target}
//	update_check                 -> {version, notes} | null
//	update_download {version}    -> {version, notes}, with `update-progress`
//	                                events {version, received, total|null}
//	update_install               -> null; the app restarts
//	update_cancel                -> null; stops a running download
func (a *App) updateCommands(m map[string]handler) {
	m["update_policy"] = command(func(ctx context.Context, _ none) (updater.Policy, error) {
		return a.updatePolicy(), nil
	})
	m["update_check"] = command(func(ctx context.Context, _ none) (*availableUpdate, error) {
		return a.checkUpdate(ctx)
	})
	m["update_download"] = command(func(ctx context.Context, p struct {
		Version string `json:"version"`
	}) (*availableUpdate, error) {
		return a.downloadUpdate(ctx, p.Version)
	})
	m["update_install"] = command(func(ctx context.Context, _ none) (any, error) {
		return nil, a.installUpdate(ctx)
	})
	m["update_cancel"] = command(func(ctx context.Context, _ none) (any, error) {
		a.cancelUpdateDownload()
		return nil, nil
	})
}
