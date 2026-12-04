package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Package is a downloaded update whose signature has been verified.
type Package struct {
	Version string
	Notes   string
	// Target is the manifest key it was downloaded for.
	Target string
	// Path is the downloaded file, named like the release asset.
	Path      string
	Signature string
}

// Progress reports a running download. Total is 0 when the size is unknown.
type Progress struct {
	Received int64
	Total    int64
}

// DownloadOptions are the inputs of Download.
type DownloadOptions struct {
	Client   *http.Client
	Manifest *Manifest
	// Target is the manifest key; empty picks DefaultTargets.
	Target string
	// Dir receives the package; it is created when missing.
	Dir string
	// PublicKey verifies the package; empty means PublicKey.
	PublicKey string
	// StallTimeout aborts a download that receives nothing for this long.
	StallTimeout time.Duration
	OnProgress   func(Progress)
}

// ErrStalled reports a download that stopped receiving data.
var ErrStalled = errors.New("the download stalled")

// Download fetches the package for opts.Target from the manifest into
// opts.Dir and verifies its signature. A package that fails verification is
// deleted. Cancel ctx to stop it.
func Download(ctx context.Context, opts DownloadOptions) (*Package, error) {
	m := opts.Manifest
	target, platform, err := m.Select(opts.Target)
	if err != nil {
		return nil, err
	}
	name, err := assetName(platform.URL)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		return nil, err
	}
	key := opts.PublicKey
	if key == "" {
		key = PublicKey
	}
	dest := filepath.Join(opts.Dir, name)
	pkg := &Package{Version: m.Version, Notes: m.Notes, Target: target, Path: dest, Signature: platform.Signature}

	// Downloaded before (an earlier prefetch): keep it if it still verifies.
	if _, err := os.Stat(dest); err == nil {
		if VerifyFile(dest, platform.Signature, key, m.Version) == nil {
			return pkg, nil
		}
		_ = os.Remove(dest)
	}

	part := dest + ".part"
	if err := fetch(ctx, opts, platform.URL, part); err != nil {
		_ = os.Remove(part)
		return nil, err
	}
	if err := VerifyFile(part, platform.Signature, key, m.Version); err != nil {
		_ = os.Remove(part)
		return nil, err
	}
	if err := os.Rename(part, dest); err != nil {
		_ = os.Remove(part)
		return nil, err
	}
	return pkg, nil
}

// assetName is the file name of the release asset at rawURL.
func assetName(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("invalid update URL %q", rawURL)
	}
	name := path.Base(u.Path)
	if name == "" || name == "." || name == "/" || name == ".." || strings.ContainsAny(name, `\:*?"<>|`) {
		return "", fmt.Errorf("invalid update URL %q", rawURL)
	}
	return name, nil
}

func fetch(ctx context.Context, opts DownloadOptions, rawURL, dest string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")

	// The stall timer runs from the request on and restarts with every read.
	var watchdog *time.Timer
	if opts.StallTimeout > 0 {
		watchdog = time.AfterFunc(opts.StallTimeout, func() { cancel(ErrStalled) })
		defer watchdog.Stop()
	}
	fail := func(err error) error {
		if cause := context.Cause(ctx); cause != nil && ctx.Err() != nil {
			return cause
		}
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: %s", resp.Status)
	}
	total := resp.ContentLength
	if total < 0 {
		total = 0
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	report := throttle(opts.OnProgress, 100*time.Millisecond)
	report(Progress{Total: total}, true)
	var received int64
	buf := make([]byte, 64<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if watchdog != nil {
				watchdog.Reset(opts.StallTimeout)
			}
			if _, err := f.Write(buf[:n]); err != nil {
				return err
			}
			received += int64(n)
			report(Progress{Received: received, Total: total}, false)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fail(rerr)
		}
	}
	if total > 0 && received != total {
		return fmt.Errorf("download incomplete: %d of %d bytes", received, total)
	}
	report(Progress{Received: received, Total: total}, true)
	return f.Close()
}

// throttle limits progress reports to one per interval, plus forced ones.
func throttle(f func(Progress), every time.Duration) func(Progress, bool) {
	if f == nil {
		return func(Progress, bool) {}
	}
	var mu sync.Mutex
	var last time.Time
	return func(p Progress, force bool) {
		mu.Lock()
		defer mu.Unlock()
		if !force && time.Since(last) < every {
			return
		}
		last = time.Now()
		f(p)
	}
}
