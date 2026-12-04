package updater

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// releaseServer serves latest.json and one package signed with the
// throwaway key, the way GitHub Releases does (the asset behind a redirect).
type releaseServer struct {
	*httptest.Server
	asset    []byte
	sig      string
	tamper   bool
	stall    chan struct{}
	requests int
	mu       sync.Mutex
}

func newReleaseServer(t *testing.T, version string) *releaseServer {
	t.Helper()
	asset := make([]byte, 300<<10)
	_, _ = rand.Read(asset)
	asset[0], asset[1] = 'M', 'Z'
	file := filepath.Join(t.TempDir(), "LowQuery-"+version+"-windows-x64-setup.exe")
	if err := os.WriteFile(file, asset, 0o644); err != nil {
		t.Fatal(err)
	}
	sig, err := SignFile(throwawayKey(t), file, version, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rs := &releaseServer{asset: asset, sig: sig}
	mux := http.NewServeMux()
	mux.HandleFunc("/latest.json", func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		p := Platform{URL: base + "/download/" + filepath.Base(file), Signature: rs.sig}
		_ = json.NewEncoder(w).Encode(Manifest{Version: version, Notes: "notes", Platforms: map[string]Platform{
			"windows-x86_64": p, "windows-x86_64-nsis": p, "linux-x86_64-deb": p,
		}})
	})
	mux.HandleFunc("/download/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/assets/"+filepath.Base(r.URL.Path), http.StatusFound)
	})
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.requests++
		rs.mu.Unlock()
		body := append([]byte(nil), rs.asset...)
		if rs.tamper {
			body[len(body)/2] ^= 0xff
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if rs.stall != nil {
			_, _ = w.Write(body[:1000])
			w.(http.Flusher).Flush()
			select {
			case <-rs.stall:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write(body)
	})
	rs.Server = httptest.NewServer(mux)
	t.Cleanup(rs.Close)
	return rs
}

func (rs *releaseServer) manifest(t *testing.T) *Manifest {
	t.Helper()
	m, err := FetchManifest(context.Background(), rs.Client(), rs.URL+"/latest.json")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDownloadEndToEnd(t *testing.T) {
	rs := newReleaseServer(t, "2.0.0")
	dir := t.TempDir()
	var progress []Progress
	opts := DownloadOptions{
		Client:     rs.Client(),
		Manifest:   rs.manifest(t),
		Target:     "linux-x86_64-deb",
		Dir:        dir,
		PublicKey:  readTestdata(t, "throwaway.key.pub"),
		OnProgress: func(p Progress) { progress = append(progress, p) },
	}
	pkg, err := Download(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Version != "2.0.0" || pkg.Notes != "notes" || pkg.Target != "linux-x86_64-deb" ||
		pkg.Path != filepath.Join(dir, "LowQuery-2.0.0-windows-x64-setup.exe") {
		t.Fatalf("%+v", pkg)
	}
	got, _ := os.ReadFile(pkg.Path)
	if len(got) != len(rs.asset) {
		t.Fatalf("size %d", len(got))
	}
	last := progress[len(progress)-1]
	if len(progress) < 2 || last.Received != int64(len(rs.asset)) || last.Total != int64(len(rs.asset)) {
		t.Fatalf("progress %+v", progress)
	}
	if _, err := os.Stat(pkg.Path + ".part"); err == nil {
		t.Fatal(".part left behind")
	}
	// What Install checks first.
	if err := VerifyFile(pkg.Path, pkg.Signature, opts.PublicKey, pkg.Version); err != nil {
		t.Fatal(err)
	}

	// Downloaded already: kept without a request.
	before := rs.requests
	if _, err := Download(context.Background(), opts); err != nil || rs.requests != before {
		t.Fatalf("second download: %v, %d requests", err, rs.requests-before)
	}
}

func TestDownloadRejectsTamperedPackage(t *testing.T) {
	rs := newReleaseServer(t, "2.0.0")
	rs.tamper = true
	dir := t.TempDir()
	_, err := Download(context.Background(), DownloadOptions{
		Client: rs.Client(), Manifest: rs.manifest(t), Target: "windows-x86_64", Dir: dir,
		PublicKey: readTestdata(t, "throwaway.key.pub"),
	})
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestDownloadRejectsOtherKey(t *testing.T) {
	rs := newReleaseServer(t, "2.0.0")
	_, err := Download(context.Background(), DownloadOptions{
		Client: rs.Client(), Manifest: rs.manifest(t), Target: "windows-x86_64", Dir: t.TempDir(),
		// The key every release is checked with by default.
		PublicKey: PublicKey,
	})
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
}

func TestDownloadRejectsOtherVersion(t *testing.T) {
	rs := newReleaseServer(t, "2.0.0")
	m := rs.manifest(t)
	m.Version = "3.0.0" // a manifest pairing a new number with an old package
	_, err := Download(context.Background(), DownloadOptions{
		Client: rs.Client(), Manifest: m, Target: "windows-x86_64", Dir: t.TempDir(),
		PublicKey: readTestdata(t, "throwaway.key.pub"),
	})
	if err == nil {
		t.Fatal("accepted")
	}
}

func TestDownloadStallAndCancel(t *testing.T) {
	rs := newReleaseServer(t, "2.0.0")
	rs.stall = make(chan struct{})
	defer close(rs.stall)
	opts := DownloadOptions{
		Client: rs.Client(), Manifest: rs.manifest(t), Target: "windows-x86_64", Dir: t.TempDir(),
		PublicKey: readTestdata(t, "throwaway.key.pub"), StallTimeout: 300 * time.Millisecond,
	}
	if _, err := Download(context.Background(), opts); !errors.Is(err, ErrStalled) {
		t.Fatalf("stall: %v", err)
	}

	opts.StallTimeout = 0
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, err := Download(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if entries, _ := os.ReadDir(opts.Dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
}
