package app

import (
	"context"
	"encoding/json"
	"log"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// Service is the one method bound to the interface. The interface calls it
// with a command name and its named arguments (see src/lib/host.ts); errors
// reach it as the JSON of *apperr.Error.
type Service struct {
	app      *App
	once     sync.Once
	handlers map[string]handler
}

func NewService(a *App) *Service { return &Service{app: a} }

func (s *Service) Invoke(ctx context.Context, command string, args json.RawMessage) (result any, err error) {
	s.once.Do(func() { s.handlers = s.app.commands() })
	h, ok := s.handlers[command]
	if !ok {
		return nil, apperr.Newf(apperr.Invalid, "This build of LowQuery cannot do that yet (%s).", command)
	}
	defer func() {
		// A driver bug must not take the whole app down.
		if r := recover(); r != nil {
			log.Printf("panic in %s: %v", command, r)
			err = apperr.Internalf("Internal error in %s: %v", command, r)
		}
	}()
	result, err = h(ctx, args)
	if err != nil {
		return nil, apperr.From(err)
	}
	return result, nil
}

// MarshalError is the Wails error marshaller: *apperr.Error becomes the
// object the interface reads (kind, message, code, position, ...).
func MarshalError(err error) []byte {
	b, jerr := json.Marshal(apperr.From(err))
	if jerr != nil {
		return nil
	}
	return b
}

// revealInFolder opens the system file manager with path selected.
func revealInFolder(path string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", "/select,", filepath.Clean(path))
	case "darwin":
		cmd = exec.Command("open", "-R", path)
	default:
		cmd = exec.Command("xdg-open", filepath.Dir(path))
	}
	if err := cmd.Start(); err != nil {
		return apperr.Internalf("Could not open the folder: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
