// Package app is the backend the interface talks to: the session registry,
// password resolution and one handler per command the interface sends
// (src/lib/api.ts). Commands keep the names and named arguments of the Tauri
// commands they replace, so the interface code stays the same.
package app

import (
	"context"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/engines"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/profiles"
	"github.com/LowBloat/LowQuery/internal/transfer"
)

type App struct {
	version  string
	profiles *profiles.Store
	window   Window
	emit     func(event string, data any)
	quit     func()

	menuMu  sync.Mutex
	menuBar func([]MenuNode)

	update updateState
	jobs   transfer.Jobs

	mu       sync.RWMutex
	sessions map[string]drivers.Session
}

// Window is what the backend needs from the main window.
type Window interface {
	// Painted is called once the page has painted and whenever the theme
	// changes, with the page background as #rrggbb.
	Painted(background string)
}

func New(version string, store *profiles.Store) *App {
	return &App{
		version:  version,
		profiles: store,
		sessions: map[string]drivers.Session{},
	}
}

// SetWindow connects the main window once it exists.
func (a *App) SetWindow(w Window) { a.window = w }

// SetEmitter connects the function that sends events to the interface
// (transfer progress, for example).
func (a *App) SetEmitter(emit func(event string, data any)) { a.emit = emit }

// SetQuit connects the function that closes the app (to let an installer
// replace it, for example).
func (a *App) SetQuit(quit func()) { a.quit = quit }

// Emit sends an event to the interface; without an emitter it does nothing.
func (a *App) Emit(event string, data any) {
	if a.emit != nil {
		a.emit(event, data)
	}
}

func (a *App) session(id string) (drivers.Session, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	s, ok := a.sessions[id]
	if !ok {
		return nil, apperr.New(apperr.NotFound, "Session closed. Connect again.")
	}
	return s, nil
}

// CloseAll closes every open session (on exit).
func (a *App) CloseAll() {
	a.mu.Lock()
	all := a.sessions
	a.sessions = map[string]drivers.Session{}
	a.mu.Unlock()
	for _, s := range all {
		_ = s.Close()
	}
}

var authFailureCodes = map[string]bool{
	"28P01": true, "28000": true, "ORA-01017": true, "ORA-01005": true,
	"1045 (28000)": true, "1044 (42000)": true, "1698 (28000)": true,
	"NOAUTH": true, "WRONGPASS": true, "AuthenticationError": true,
}

func isAuthFailure(e *apperr.Error) bool {
	return authFailureCodes[e.Code] ||
		strings.HasPrefix(e.Code, "Msg 18456,") ||
		strings.Contains(e.Message, "password")
}

// openWithPassword resolves the password: the one provided now, the one in
// the credential store, or none (trust authentication, for example). Asks
// for it when the user chose not to save it.
func openWithPassword(ctx context.Context, profile model.ConnectionProfile, password *string) (drivers.Session, error) {
	// SQLite files and Windows-authenticated SQL Server need no password.
	if profile.Engine == model.SQLite || (profile.Engine == model.SQLServer && profile.WindowsAuth) {
		return engines.Open(ctx, profile, nil)
	}
	provided := password != nil
	if password == nil {
		password, _ = profiles.StoredPassword(profile.ID)
	}
	if password == nil && !profile.SavePassword {
		return nil, apperr.New(apperr.PasswordRequired, "Enter the password.")
	}
	hadPassword := password != nil
	s, err := engines.Open(ctx, profile, password)
	if err != nil && !provided {
		if e := apperr.From(err); isAuthFailure(e) {
			msg := "Enter the password."
			if hadPassword {
				msg = "The saved password was rejected."
			}
			out := apperr.New(apperr.PasswordRequired, msg)
			out.Detail = e.Error()
			return nil, out
		}
	}
	return s, err
}

func (a *App) testConnection(ctx context.Context, profile model.ConnectionProfile, password *string) (model.ServerInfo, error) {
	s, err := openWithPassword(ctx, profile, password)
	if err != nil {
		return model.ServerInfo{}, err
	}
	defer s.Close()
	return model.ServerInfo{ServerVersion: s.ServerVersion()}, nil
}

func (a *App) openSession(ctx context.Context, profileID string, password *string) (model.SessionInfo, error) {
	profile, err := a.profiles.Get(profileID)
	if err != nil {
		return model.SessionInfo{}, err
	}
	s, err := openWithPassword(ctx, profile, password)
	if err != nil {
		return model.SessionInfo{}, err
	}
	// A password typed at connect time is kept when the profile saves
	// passwords, so the next connection does not ask again.
	if password != nil && profile.SavePassword {
		_ = profiles.RememberPassword(profile.ID, *password)
	}
	id := uuid.NewString()
	info := model.SessionInfo{
		SessionID:     id,
		ProfileID:     profileID,
		Engine:        s.Engine(),
		ServerVersion: s.ServerVersion(),
		CurrentUser:   s.CurrentUser(),
		CurrentSchema: s.CurrentSchema(),
		Autocommit:    s.TxState().Autocommit,
	}
	a.mu.Lock()
	a.sessions[id] = s
	a.mu.Unlock()
	return info, nil
}

func (a *App) closeSession(id string) {
	a.mu.Lock()
	s, ok := a.sessions[id]
	delete(a.sessions, id)
	a.mu.Unlock()
	if ok {
		// A running statement keeps the driver busy; close once it returns.
		go s.Close()
	}
}

func (a *App) execute(ctx context.Context, sessionID string, req model.ExecRequest) (*model.ExecResult, error) {
	s, err := a.session(sessionID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.SQL) == "" {
		return nil, apperr.New(apperr.Invalid, "Nothing to execute.")
	}
	r, err := s.Execute(ctx, req)
	if err != nil {
		return nil, err
	}
	r.Normalize()
	return r, nil
}

func (a *App) applyChanges(ctx context.Context, sessionID string, req model.ApplyRequest) (*model.ApplyResult, error) {
	s, err := a.session(sessionID)
	if err != nil {
		return nil, err
	}
	if len(req.Changes) == 0 {
		return &model.ApplyResult{InTransaction: s.TxState().InTransaction}, nil
	}
	if len(req.Target.Key) == 0 {
		return nil, apperr.New(apperr.Invalid, "This result has no key to identify its rows.")
	}
	return s.ApplyChanges(ctx, req)
}

func (a *App) objectDDL(ctx context.Context, sessionID, schema, name, kind string) (string, error) {
	s, err := a.session(sessionID)
	if err != nil {
		return "", err
	}
	ddl, err := s.ObjectDDL(ctx, schema, name, kind)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(ddl) == "" {
		return "", apperr.Newf(apperr.NotFound,
			"The database returned no definition for %s. It may be encrypted, or this user may lack the privilege to read it.", name)
	}
	return ddl, nil
}
