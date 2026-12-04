package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// latestManifest is the update manifest every release publishes.
const latestManifest = "https://github.com/LowBloat/LowQuery/releases/latest/download/latest.json"

// A check that hangs (a network that changed under it, a sleeping laptop)
// would otherwise keep every later check waiting.
const updateCheckTimeout = 30 * time.Second

type availableUpdate struct {
	Version string `json:"version"`
	Notes   string `json:"notes"`
}

// checkUpdate returns the latest release when it is newer than this build.
func (a *App) checkUpdate(ctx context.Context) (*availableUpdate, error) {
	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestManifest, nil)
	if err != nil {
		return nil, apperr.Internalf("%v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, apperr.Connectionf("Could not check for updates: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apperr.Connectionf("Could not check for updates: %s", resp.Status)
	}
	var latest availableUpdate
	if err := json.NewDecoder(resp.Body).Decode(&latest); err != nil {
		return nil, apperr.Connectionf("Could not read the update manifest: %v", err)
	}
	if !newerVersion(latest.Version, a.version) {
		return nil, nil
	}
	latest.Version = strings.TrimPrefix(latest.Version, "v")
	return &latest, nil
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
