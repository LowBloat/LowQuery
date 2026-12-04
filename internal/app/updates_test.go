package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/updater"
)

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"0.5.8", "0.5.7", true},
		{"v0.6.0", "0.5.7", true},
		{"0.5.7", "0.5.7", false},
		{"0.5.6", "0.5.7", false},
		{"1.0.0", "0.99.99", true},
		{"0.10.0", "0.9.0", true},
		{"0.5.7-beta.1", "0.5.7", false},
	}
	for _, c := range cases {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// updateServer serves latest.json for version 2.0.0 and its package,
// signed with the throwaway key of the updater tests.
type updateServer struct {
	*httptest.Server
	requests atomic.Int32
	stall    chan struct{}
}

func newUpdateServer(t *testing.T, policy updater.Policy) *updateServer {
	t.Helper()
	testdata := filepath.Join("..", "updater", "testdata")
	keyText, err := os.ReadFile(filepath.Join(testdata, "throwaway.key"))
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := os.ReadFile(filepath.Join(testdata, "throwaway.key.pub"))
	key, err := updater.LoadSecretKey(string(keyText), "throwaway-pass")
	if err != nil {
		t.Fatal(err)
	}
	asset := make([]byte, 200<<10)
	copy(asset, "MZ")
	file := filepath.Join(t.TempDir(), "LowQuery-2.0.0-windows-x64-setup.exe")
	if err := os.WriteFile(file, asset, 0o644); err != nil {
		t.Fatal(err)
	}
	sig, err := updater.SignFile(key, file, "2.0.0", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	us := &updateServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/latest.json", func(w http.ResponseWriter, r *http.Request) {
		p := updater.Platform{URL: "http://" + r.Host + "/asset/" + filepath.Base(file), Signature: sig}
		_ = json.NewEncoder(w).Encode(updater.Manifest{Version: "v2.0.0", Notes: "What's new", Platforms: map[string]updater.Platform{
			"windows-x86_64": p, "windows-x86_64-nsis": p, "darwin-aarch64": p, "darwin-x86_64": p, "linux-x86_64-deb": p,
		}})
	})
	mux.HandleFunc("/asset/", func(w http.ResponseWriter, r *http.Request) {
		us.requests.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(asset)))
		if us.stall != nil {
			_, _ = w.Write(asset[:1000])
			w.(http.Flusher).Flush()
			select {
			case <-us.stall:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write(asset)
	})
	us.Server = httptest.NewServer(mux)
	t.Cleanup(us.Close)

	dir := t.TempDir()
	saved := []any{manifestURL, updatePublicKey, detectPolicy, updateDir}
	manifestURL = us.URL + "/latest.json"
	updatePublicKey = string(pub)
	detectPolicy = func() updater.Policy { return policy }
	updateDir = func(version string) string { return filepath.Join(dir, version) }
	t.Cleanup(func() {
		manifestURL = saved[0].(string)
		updatePublicKey = saved[1].(string)
		detectPolicy = saved[2].(func() updater.Policy)
		updateDir = saved[3].(func(string) string)
	})
	return us
}

var installable = updater.Policy{Channel: "deb", CanInstall: true, Target: func() *string { s := "linux-x86_64-deb"; return &s }()}

type events struct {
	mu   sync.Mutex
	list []updateProgress
}

func (e *events) emit(name string, data any) {
	if name != updater.ProgressEvent {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, data.(updateProgress))
}

func (e *events) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.list)
}

func TestUpdateCheckDownload(t *testing.T) {
	us := newUpdateServer(t, installable)
	a := New("1.0.0", nil)
	ev := &events{}
	a.SetEmitter(ev.emit)
	ctx := context.Background()

	if p := a.updatePolicy(); p.Channel != "deb" || !p.CanInstall {
		t.Fatalf("policy %+v", p)
	}
	found, err := a.checkUpdate(ctx)
	if err != nil || found == nil || found.Version != "2.0.0" || found.Notes != "What's new" {
		t.Fatalf("check: %+v %v", found, err)
	}

	// Two requests at once (background prefetch and the dialog): one download.
	var wg sync.WaitGroup
	results := make([]*availableUpdate, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = a.downloadUpdate(ctx, "2.0.0")
		}()
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil || results[i].Version != "2.0.0" {
			t.Fatalf("download %d: %+v %v", i, results[i], errs[i])
		}
	}
	if n := us.requests.Load(); n != 1 {
		t.Fatalf("%d downloads", n)
	}
	last := ev.list[len(ev.list)-1]
	if last.Version != "2.0.0" || last.Total == nil || last.Received != *last.Total {
		t.Fatalf("last progress %+v", last)
	}
	ready := a.updates().ready
	if ready == nil || filepath.Base(ready.Path) != "LowQuery-2.0.0-windows-x64-setup.exe" || ready.Target != "linux-x86_64-deb" {
		t.Fatalf("ready %+v", ready)
	}
	// Already downloaded.
	if _, err := a.downloadUpdate(ctx, "2.0.0"); err != nil || us.requests.Load() != 1 {
		t.Fatalf("again: %v, %d downloads", err, us.requests.Load())
	}
}

func TestUpdateDownloadCancel(t *testing.T) {
	us := newUpdateServer(t, installable)
	us.stall = make(chan struct{})
	defer close(us.stall)
	a := New("1.0.0", nil)
	ev := &events{}
	a.SetEmitter(ev.emit)

	done := make(chan error, 1)
	go func() {
		_, err := a.downloadUpdate(context.Background(), "2.0.0")
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for ev.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	a.cancelUpdateDownload()
	select {
	case err := <-done:
		if e := apperr.From(err); e.Kind != apperr.Cancelled {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the download")
	}
	if a.updates().ready != nil {
		t.Fatal("cancelled download marked ready")
	}
}

func TestUpdateRefusals(t *testing.T) {
	newUpdateServer(t, updater.Policy{Channel: "portable"})
	ctx := context.Background()

	// Up to date.
	current := New("2.0.0", nil)
	if found, err := current.checkUpdate(ctx); err != nil || found != nil {
		t.Fatalf("check: %+v %v", found, err)
	}
	// A copy that cannot install neither downloads nor installs.
	a := New("1.0.0", nil)
	if _, err := a.downloadUpdate(ctx, "2.0.0"); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("download: %v", err)
	}
	if err := a.installUpdate(ctx); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("install: %v", err)
	}
}

func TestUpdateInstallNeedsDownload(t *testing.T) {
	newUpdateServer(t, installable)
	a := New("1.0.0", nil)
	quit := false
	a.SetQuit(func() { quit = true })
	err := a.installUpdate(context.Background())
	if err == nil || apperr.From(err).Message != "Download the update first." || quit {
		t.Fatalf("got %v, quit %v", err, quit)
	}
	// Up to date: the download says so.
	b := New("2.0.0", nil)
	if _, err := b.downloadUpdate(context.Background(), "2.0.0"); apperr.From(err).Kind != apperr.NotFound {
		t.Fatalf("got %v", err)
	}
}
