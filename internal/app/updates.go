package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/updater"
)

// Where updates come from and the key they are checked with; tests point
// them at a local server and a throwaway key.
var (
	manifestURL     = updater.ManifestURL
	updatePublicKey = updater.PublicKey
	detectPolicy    = updater.DetectCurrent
	updateDir       = func(version string) string {
		return filepath.Join(os.TempDir(), "LowQuery-update", version)
	}
)

const (
	// A check that hangs (a network that changed under it, a sleeping
	// laptop) would otherwise keep every later check waiting.
	updateCheckTimeout = 30 * time.Second
	// A download stops when nothing arrives for this long, or when it has
	// not finished after the second limit.
	updateStallTimeout    = 60 * time.Second
	updateDownloadTimeout = 30 * time.Minute
)

type availableUpdate struct {
	Version string `json:"version"`
	Notes   string `json:"notes"`
}

// updateProgress is the payload of the `update-progress` event. Total is
// null when the server does not send the size.
type updateProgress struct {
	Version  string `json:"version"`
	Received int64  `json:"received"`
	Total    *int64 `json:"total"`
}

// updateState is the self-update state of one App: the policy, the manifest
// of the last check, the running download and the verified package.
type updateState struct {
	mu       sync.Mutex
	policy   *updater.Policy
	manifest *updater.Manifest
	job      *downloadJob
	ready    *updater.Package
}

type downloadJob struct {
	version string
	cancel  context.CancelFunc
	done    chan struct{}
	pkg     *updater.Package
	err     error
}

func (a *App) updates() *updateState { return &a.update }

// updatePolicy detects once whether this copy can install updates.
func (a *App) updatePolicy() updater.Policy {
	u := a.updates()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.policy == nil {
		p := detectPolicy()
		u.policy = &p
	}
	return *u.policy
}

// checkUpdate returns the latest release when it is newer than this build.
func (a *App) checkUpdate(ctx context.Context) (*availableUpdate, error) {
	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	m, err := updater.FetchManifest(ctx, nil, manifestURL)
	if err != nil {
		return nil, apperr.Connectionf("Could not check for updates: %v", err)
	}
	u := a.updates()
	u.mu.Lock()
	u.manifest = m
	u.mu.Unlock()
	if !newerVersion(m.Version, a.version) {
		return nil, nil
	}
	return &availableUpdate{Version: m.Version, Notes: m.Notes}, nil
}

// downloadUpdate downloads and verifies the update to version (or a newer
// one, if a release came out since the check). A call for the version
// already downloading waits for that download; a call for another version
// cancels it.
func (a *App) downloadUpdate(ctx context.Context, version string) (*availableUpdate, error) {
	policy := a.updatePolicy()
	if !policy.CanInstall {
		return nil, apperr.New(apperr.Invalid, updater.ErrCannotInstall.Error())
	}
	version = strings.TrimPrefix(version, "v")
	u := a.updates()
	u.mu.Lock()
	if r := u.ready; r != nil && r.Version == version && fileExists(r.Path) {
		u.mu.Unlock()
		return &availableUpdate{Version: r.Version, Notes: r.Notes}, nil
	}
	job := u.job
	if job == nil || job.version != version {
		if job != nil {
			job.cancel()
		}
		job = a.startDownload(u, version, policy)
	}
	u.mu.Unlock()

	select {
	case <-job.done:
	case <-ctx.Done():
		return nil, apperr.CancelledErr()
	}
	if job.err != nil {
		if errors.Is(job.err, context.Canceled) {
			return nil, apperr.CancelledErr()
		}
		var e *apperr.Error
		if errors.As(job.err, &e) {
			return nil, e
		}
		return nil, apperr.Connectionf("Could not download the update: %v", job.err)
	}
	return &availableUpdate{Version: job.pkg.Version, Notes: job.pkg.Notes}, nil
}

// startDownload runs a download job in the background. Called with u.mu held.
func (a *App) startDownload(u *updateState, version string, policy updater.Policy) *downloadJob {
	ctx, cancel := context.WithTimeout(context.Background(), updateDownloadTimeout)
	job := &downloadJob{version: version, cancel: cancel, done: make(chan struct{})}
	u.job = job
	manifest := u.manifest
	target := ""
	if policy.Target != nil {
		target = *policy.Target
	}
	go func() {
		defer cancel()
		job.pkg, job.err = a.runDownload(ctx, manifest, version, target)
		u.mu.Lock()
		if u.job == job {
			u.job = nil
			if job.err == nil {
				u.ready = job.pkg
			}
		}
		u.mu.Unlock()
		close(job.done)
	}()
	return job
}

func (a *App) runDownload(ctx context.Context, m *updater.Manifest, version, target string) (*updater.Package, error) {
	if m == nil || m.Version != version {
		var err error
		m, err = updater.FetchManifest(ctx, nil, manifestURL)
		if err != nil {
			return nil, err
		}
	}
	if !newerVersion(m.Version, a.version) {
		return nil, apperr.New(apperr.NotFound, "LowQuery is up to date.")
	}
	dir := updateDir(m.Version)
	removeOtherDownloads(dir)
	return updater.Download(ctx, updater.DownloadOptions{
		Manifest:     m,
		Target:       target,
		Dir:          dir,
		PublicKey:    updatePublicKey,
		StallTimeout: updateStallTimeout,
		OnProgress: func(p updater.Progress) {
			ev := updateProgress{Version: m.Version, Received: p.Received}
			if p.Total > 0 {
				ev.Total = &p.Total
			}
			a.Emit(updater.ProgressEvent, ev)
		},
	})
}

// removeOtherDownloads deletes packages of other versions next to dir.
func removeOtherDownloads(dir string) {
	parent := filepath.Dir(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && e.Name() != filepath.Base(dir) {
			_ = os.RemoveAll(filepath.Join(parent, e.Name()))
		}
	}
}

// cancelUpdateDownload stops a running download.
func (a *App) cancelUpdateDownload() {
	u := a.updates()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.job != nil {
		u.job.cancel()
	}
}

// installUpdate installs the downloaded update and restarts: the Windows
// setup restarts the app itself; elsewhere the new copy is started here.
// Either way this copy then quits.
func (a *App) installUpdate(ctx context.Context) error {
	policy := a.updatePolicy()
	if !policy.CanInstall {
		return apperr.New(apperr.Invalid, updater.ErrCannotInstall.Error())
	}
	u := a.updates()
	u.mu.Lock()
	job, pkg := u.job, u.ready
	u.mu.Unlock()
	// Still downloading, or the download was deleted since (temp cleanup):
	// download first.
	if job != nil || (pkg != nil && !fileExists(pkg.Path)) {
		version := ""
		if job != nil {
			version = job.version
		} else {
			version = pkg.Version
		}
		if _, err := a.downloadUpdate(ctx, version); err != nil {
			return err
		}
		u.mu.Lock()
		pkg = u.ready
		u.mu.Unlock()
	}
	if pkg == nil {
		return apperr.New(apperr.Invalid, "Download the update first.")
	}
	if err := updater.Install(pkg, policy, updatePublicKey); err != nil {
		return apperr.Internalf("Could not install the update: %v", err)
	}
	if err := updater.Relaunch(policy); err != nil {
		return apperr.Internalf("LowQuery %s is installed. Restart LowQuery to use it (%v).", pkg.Version, err)
	}
	if a.quit != nil {
		// After the reply, so the interface is not left waiting.
		go a.quit()
	}
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// newerVersion reports whether semver a is newer than b. Pre-release and
// build suffixes are ignored.
func newerVersion(a, b string) bool {
	pa, pb := versionParts(a), versionParts(b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func versionParts(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, part := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(part)
	}
	return out
}
