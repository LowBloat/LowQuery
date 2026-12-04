package app

import (
	"context"
	"encoding/json"
	"os"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers/oracle"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/textcodec"
)

type handler func(ctx context.Context, args json.RawMessage) (any, error)

// command adapts a typed function to a handler: args holds the named
// arguments the interface sends, decoded into A.
func command[A any, R any](f func(ctx context.Context, a A) (R, error)) handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args A
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, apperr.Invalidf("Invalid arguments: %v", err)
			}
		}
		return f(ctx, args)
	}
}

type none struct{}

type sessionArgs struct {
	SessionID string `json:"sessionId"`
}

func (a *App) commands() map[string]handler {
	m := map[string]handler{
		"list_profiles": command(func(ctx context.Context, _ none) ([]model.ConnectionProfile, error) {
			return a.profiles.List()
		}),
		"save_profile": command(func(ctx context.Context, p struct {
			Profile  model.ConnectionProfile `json:"profile"`
			Password *string                 `json:"password"`
		}) (model.ConnectionProfile, error) {
			return a.profiles.Save(p.Profile, p.Password)
		}),
		"delete_profile": command(func(ctx context.Context, p struct {
			ID string `json:"id"`
		}) (any, error) {
			return nil, a.profiles.Delete(p.ID)
		}),
		"test_connection": command(func(ctx context.Context, p struct {
			Profile  model.ConnectionProfile `json:"profile"`
			Password *string                 `json:"password"`
		}) (model.ServerInfo, error) {
			return a.testConnection(ctx, p.Profile, p.Password)
		}),
		"open_session": command(func(ctx context.Context, p struct {
			ProfileID string  `json:"profileId"`
			Password  *string `json:"password"`
		}) (model.SessionInfo, error) {
			return a.openSession(ctx, p.ProfileID, p.Password)
		}),
		"close_session": command(func(ctx context.Context, p sessionArgs) (any, error) {
			a.closeSession(p.SessionID)
			return nil, nil
		}),
		"execute": command(func(ctx context.Context, p struct {
			SessionID string            `json:"sessionId"`
			Request   model.ExecRequest `json:"request"`
		}) (*model.ExecResult, error) {
			return a.execute(ctx, p.SessionID, p.Request)
		}),
		"apply_changes": command(func(ctx context.Context, p struct {
			SessionID string             `json:"sessionId"`
			Request   model.ApplyRequest `json:"request"`
		}) (*model.ApplyResult, error) {
			return a.applyChanges(ctx, p.SessionID, p.Request)
		}),
		"cancel_query": command(func(ctx context.Context, p sessionArgs) (any, error) {
			s, err := a.session(p.SessionID)
			if err != nil {
				return nil, err
			}
			return nil, s.Cancel(ctx)
		}),
		"set_autocommit": command(func(ctx context.Context, p struct {
			SessionID string `json:"sessionId"`
			On        bool   `json:"on"`
		}) (model.TxState, error) {
			s, err := a.session(p.SessionID)
			if err != nil {
				return model.TxState{}, err
			}
			return s.SetAutocommit(ctx, p.On)
		}),
		"commit": command(func(ctx context.Context, p sessionArgs) (model.TxState, error) {
			s, err := a.session(p.SessionID)
			if err != nil {
				return model.TxState{}, err
			}
			return s.EndTransaction(ctx, true)
		}),
		"rollback": command(func(ctx context.Context, p sessionArgs) (model.TxState, error) {
			s, err := a.session(p.SessionID)
			if err != nil {
				return model.TxState{}, err
			}
			return s.EndTransaction(ctx, false)
		}),
		"list_schemas": command(func(ctx context.Context, p sessionArgs) ([]string, error) {
			s, err := a.session(p.SessionID)
			if err != nil {
				return nil, err
			}
			return nonNil(s.ListSchemas(ctx))
		}),
		"list_objects": command(func(ctx context.Context, p struct {
			SessionID string `json:"sessionId"`
			Schema    string `json:"schema"`
		}) ([]model.DbObject, error) {
			s, err := a.session(p.SessionID)
			if err != nil {
				return nil, err
			}
			return nonNil(s.ListObjects(ctx, p.Schema))
		}),
		"list_columns": command(func(ctx context.Context, p struct {
			SessionID string `json:"sessionId"`
			Schema    string `json:"schema"`
			Table     string `json:"table"`
		}) ([]model.DbColumn, error) {
			s, err := a.session(p.SessionID)
			if err != nil {
				return nil, err
			}
			return nonNil(s.ListColumns(ctx, p.Schema, p.Table))
		}),
		"object_ddl": command(func(ctx context.Context, p struct {
			SessionID string `json:"sessionId"`
			Schema    string `json:"schema"`
			Name      string `json:"name"`
			Kind      string `json:"kind"`
		}) (string, error) {
			return a.objectDDL(ctx, p.SessionID, p.Schema, p.Name, p.Kind)
		}),
		// A SQL script as text, whatever its encoding (UTF-8, UTF-16,
		// Windows-1252).
		"read_sql_file": command(func(ctx context.Context, p struct {
			Path string `json:"path"`
		}) (string, error) {
			b, err := os.ReadFile(p.Path)
			if err != nil {
				return "", apperr.Internalf("%v", err)
			}
			text, _ := textcodec.Decode(b)
			return text, nil
		}),
		// Writes a file the user picked in the "Save as" dialog.
		"write_text_file": command(func(ctx context.Context, p struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}) (any, error) {
			if err := os.WriteFile(p.Path, []byte(p.Content), 0o644); err != nil {
				return nil, apperr.Internalf("%v", err)
			}
			return nil, nil
		}),

		// Host services the Tauri plugins used to provide.
		"oracle_tns_sources": command(func(ctx context.Context, _ none) ([]oracle.TNSSource, error) {
			return oracle.TNSSources(), nil
		}),
		"oracle_tns_folder": command(func(ctx context.Context, p struct {
			Path string `json:"path"`
		}) (*oracle.TNSSource, error) {
			return oracle.TNSFolder(p.Path)
		}),
		"app_version": command(func(ctx context.Context, _ none) (string, error) {
			return a.version, nil
		}),
		"window_painted": command(func(ctx context.Context, p struct {
			Background string `json:"background"`
		}) (any, error) {
			if a.window != nil {
				a.window.Painted(p.Background)
			}
			return nil, nil
		}),
		"reveal_item_in_dir": command(func(ctx context.Context, p struct {
			Path string `json:"path"`
		}) (any, error) {
			return nil, revealInFolder(p.Path)
		}),
		// Self-update arrives with the installers; until then this build
		// only learns about new versions.
		"update_policy": command(func(ctx context.Context, _ none) (map[string]any, error) {
			return map[string]any{"channel": "portable", "canInstall": false, "target": nil}, nil
		}),
		"update_check": command(func(ctx context.Context, _ none) (*availableUpdate, error) {
			return a.checkUpdate(ctx)
		}),
	}
	a.transferCommands(m)
	a.integrationCommands(m)
	return m
}

// nonNil turns a nil list into an empty one, so the interface gets [].
func nonNil[T any](list []T, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []T{}
	}
	return list, nil
}
