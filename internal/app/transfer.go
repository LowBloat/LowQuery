package app

import (
	"context"

	"github.com/LowBloat/LowQuery/internal/transfer"
)

// transferCommands adds the export and import commands. A job runs on a
// session the interface opened for it; cancelling it also stops the query
// running on the server.
func (a *App) transferCommands(m map[string]handler) {
	m["transfer_export"] = command(func(ctx context.Context, p struct {
		Request transfer.ExportRequest `json:"request"`
	}) (*transfer.ExportSummary, error) {
		s, err := a.session(p.Request.SessionID)
		if err != nil {
			return nil, err
		}
		jctx := a.jobs.Start(ctx, p.Request.JobID, s)
		defer a.jobs.Finish(p.Request.JobID)
		return transfer.Export(jctx, s, p.Request, a.reportProgress)
	})
	m["transfer_import_preview"] = command(func(ctx context.Context, p struct {
		Path    string               `json:"path"`
		Options transfer.ReadOptions `json:"options"`
	}) (*transfer.ImportPreview, error) {
		return transfer.PreviewFile(p.Path, p.Options)
	})
	m["transfer_import"] = command(func(ctx context.Context, p struct {
		Request transfer.ImportRequest `json:"request"`
	}) (*transfer.ImportSummary, error) {
		s, err := a.session(p.Request.SessionID)
		if err != nil {
			return nil, err
		}
		jctx := a.jobs.Start(ctx, p.Request.JobID, s)
		defer a.jobs.Finish(p.Request.JobID)
		return transfer.Import(jctx, s, p.Request, a.reportProgress)
	})
	m["transfer_cancel"] = command(func(ctx context.Context, p struct {
		JobID string `json:"jobId"`
	}) (any, error) {
		if s, ok := a.jobs.Cancel(p.JobID); ok {
			_ = s.Cancel(ctx)
		}
		return nil, nil
	})
}

func (a *App) reportProgress(p transfer.Progress) { a.Emit(transfer.ProgressEvent, p) }
