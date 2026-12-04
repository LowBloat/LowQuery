// LowQuery: a lightweight multi-database SQL client.
package main

import (
	"embed"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/LowBloat/LowQuery/internal/app"
	"github.com/LowBloat/LowQuery/internal/profiles"
)

// The interface, built by `bun run build` into dist/.
//
//go:embed all:dist
var assets embed.FS

// The app version comes from package.json, the one place releases bump.
//
//go:embed package.json
var packageJSON []byte

// How long the window waits for the page before it is shown anyway, so a
// page that fails to load never leaves an invisible app.
const firstShowFallback = 5 * time.Second

func main() {
	var pkg struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(packageJSON, &pkg)

	configDir, err := os.UserConfigDir()
	if err != nil {
		log.Fatalf("user configuration directory unavailable: %v", err)
	}
	// Same folder the first releases used: %APPDATA%\LowBloat\LowQuery\config
	// on Windows, ~/Library/Application Support/dev.LowBloat.LowQuery on
	// macOS, ~/.config/lowquery on Linux.
	store, err := profiles.NewStore(appConfigDir(configDir))
	if err != nil {
		log.Fatalf("could not create the configuration directory: %v", err)
	}

	backend := app.New(pkg.Version, store)
	wails := application.New(application.Options{
		Name:        "LowQuery",
		Description: "A lightweight multi-database SQL client",
		Services: []application.Service{
			application.NewService(app.NewService(backend)),
		},
		MarshalError: app.MarshalError,
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		Windows: application.WindowsOptions{
			WebviewUserDataPath: webviewDataDir(),
			// Extra browser arguments for tests: --remote-debugging-port=9333
			// lets them drive the window over CDP. Wails blanks WebView2's own
			// WEBVIEW2_* variables, hence a variable of ours.
			AdditionalBrowserArgs: strings.Fields(os.Getenv("LQ_WEBVIEW_ARGS")),
		},
		OnShutdown: backend.CloseAll,
	})

	// The window starts hidden so the webview's white background never shows
	// while the page loads; the page shows it once it has painted.
	win := wails.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "main",
		Title:            "LowQuery",
		Width:            1280,
		Height:           800,
		MinWidth:         720,
		MinHeight:        480,
		Frameless:        true,
		Hidden:           true,
		BackgroundColour: application.NewRGB(0x11, 0x11, 0x11),
		URL:              "/",
		Mac: application.MacWindow{
			TitleBar:                application.MacTitleBarHiddenInset,
			InvisibleTitleBarHeight: 40,
		},
	})
	frame := &mainWindow{win: win}
	backend.SetWindow(frame)
	backend.SetEmitter(func(event string, data any) { wails.Event.Emit(event, data) })
	time.AfterFunc(firstShowFallback, frame.showFirstTime)

	if err := wails.Run(); err != nil {
		log.Fatal(err)
	}
}

func appConfigDir(base string) string {
	switch {
	case filepath.Base(base) == "Application Support": // macOS
		return filepath.Join(base, "dev.LowBloat.LowQuery")
	case os.PathSeparator == '\\': // Windows: %APPDATA%
		return filepath.Join(base, "LowBloat", "LowQuery", "config")
	default:
		return filepath.Join(base, "lowquery")
	}
}

// webviewDataDir is the WebView2 profile (local storage with editor drafts,
// cache) on Windows: %LOCALAPPDATA%\LowBloat\LowQuery\WebView. LQ_WEBVIEW_DATA
// overrides it, so a test copy does not share the profile of the one in use.
func webviewDataDir() string {
	if dir := os.Getenv("LQ_WEBVIEW_DATA"); dir != "" {
		return dir
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		return filepath.Join(local, "LowBloat", "LowQuery", "WebView")
	}
	return ""
}

type mainWindow struct {
	win   *application.WebviewWindow
	shown sync.Once
}

func (w *mainWindow) showFirstTime() {
	w.shown.Do(func() {
		w.win.Show()
		w.win.Focus()
	})
}

// Painted gives the native window the page background, so resizing never
// uncovers another color, and shows it the first time.
func (w *mainWindow) Painted(background string) {
	if r, g, b, ok := parseHex(background); ok {
		w.win.SetBackgroundColour(application.NewRGB(r, g, b))
	}
	w.showFirstTime()
}

func parseHex(s string) (r, g, b uint8, ok bool) {
	s = strings.TrimPrefix(s, "#")
	if len(s) != 6 {
		return 0, 0, 0, false
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return uint8(v >> 16), uint8(v >> 8), uint8(v), true
}
