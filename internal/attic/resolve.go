package attic

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// CacheDirName is the dotted directory, inside a reviewed folder, where mus
// caches the fetched apply manifest. It lives inside root but check/apply treat
// it as a signpost (isSignpostOrManifestArtifact excuses ".attic/"), so it never
// trips the "un-manifested file" refusal and is not deleted by --remove.
const CacheDirName = ".attic"

// cacheMarkerName records what was fetched, so a later run can tell whether the
// cache is for this folder and whether the server has a newer version.
const cacheMarkerName = "fetch.json"

// cacheMarker is the small JSON written beside a cached manifest.
type cacheMarker struct {
	Archive   string `json:"archive"`
	Folder    string `json:"folder"`
	FetchedAt string `json:"fetched_at"`
	// ETag is the server's manifest ETag at fetch time, if it sent one. Empty
	// means the server exposed no freshness signal, so the cache cannot be
	// proven current and ResolveManifest re-fetches rather than trust it.
	ETag string `json:"etag"`
}

// ResolveOptions controls how ResolveManifest finds a manifest.
type ResolveOptions struct {
	// ManifestDir, if set, is used verbatim (the explicit --manifest-dir path);
	// no fetch happens. Empty → resolve via the folder's cache, fetching if
	// missing or stale.
	ManifestDir string
	// FolderAbs is the absolute, symlink-resolved folder being checked/applied.
	// Required when ManifestDir is empty.
	FolderAbs string
	// Refresh forces a re-fetch even if a current cache exists.
	Refresh bool
	// Fetch options passed through to a fetch (base URL, keys dir, archive).
	Fetch FetchOptions
	// Warnf, if set, receives human-readable progress/warnings (e.g. "fetching,
	// this may take a while"). nil → silent.
	Warnf func(format string, args ...any)
	// Now overrides time.Now (tests).
	Now func() time.Time
}

func (o ResolveOptions) warnf(format string, args ...any) {
	if o.Warnf != nil {
		o.Warnf(format, args...)
	}
}

func (o ResolveOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// ResolveManifest returns a loaded manifest for a check/apply run.
//
//   - If opts.ManifestDir is set, it loads that directory directly (no network).
//   - Otherwise it uses <FolderAbs>/.attic as the cache: if a cached manifest is
//     present and provably current, it uses it; if it is missing, stale, or its
//     freshness cannot be confirmed, it fetches (warning that this may take a
//     while) into the cache and uses the fresh copy.
//   - If a fetch fails but a cache exists, it falls back to the cache with a loud
//     warning that it may be stale. A fetch failure with no cache is fatal.
func ResolveManifest(ctx context.Context, opts ResolveOptions) (*Manifest, error) {
	if opts.ManifestDir != "" {
		return Load(opts.ManifestDir)
	}
	if opts.FolderAbs == "" {
		return nil, fmt.Errorf("ResolveManifest: FolderAbs is required when ManifestDir is empty")
	}

	cacheDir := filepath.Join(opts.FolderAbs, CacheDirName)
	marker, haveCache := readCacheMarker(cacheDir)

	decision, reason := decideFetch(haveCache, marker, opts)
	if !decision {
		opts.warnf("using cached attic manifest in %s (%s)", cacheDir, reason)
		return Load(cacheDir)
	}

	opts.warnf("fetching attic manifest for %s — this may take a while…", opts.FolderAbs)
	fetchOpts := opts.Fetch
	fetchOpts.DestDir = cacheDir
	res, fetchErr := Fetch(ctx, opts.FolderAbs, fetchOpts)
	if fetchErr != nil {
		if haveCache {
			opts.warnf("fetch failed (%v) — FALLING BACK to the cached manifest in %s, which MAY BE STALE", fetchErr, cacheDir)
			return Load(cacheDir)
		}
		return nil, fmt.Errorf("fetch attic manifest: %w", fetchErr)
	}

	// Record what we fetched so the next run can judge freshness.
	writeCacheMarker(cacheDir, cacheMarker{
		Archive:   res.Archive,
		Folder:    res.Folder,
		FetchedAt: opts.now().UTC().Format(time.RFC3339),
		ETag:      res.ETag,
	}, opts)

	return Load(cacheDir)
}

// decideFetch decides whether to re-fetch. Returns (fetch?, human reason).
//
// Policy:
//   - --refresh → always fetch.
//   - no cache → fetch.
//   - cache present, server reports an ETag that matches the cached one → use
//     cache (cheap freshness probe succeeded).
//   - cache present but freshness cannot be confirmed (server gives no ETag, or
//     the probe fails) → fetch, because a silently-stale manifest would be used
//     against a possibly re-reviewed project. Correctness over a saved download.
func decideFetch(haveCache bool, marker cacheMarker, opts ResolveOptions) (bool, string) {
	if opts.Refresh {
		return true, "refresh requested"
	}
	if !haveCache {
		return true, "no cached manifest"
	}

	serverETag, ok := probeETag(opts, marker)
	switch {
	case ok && serverETag != "" && serverETag == marker.ETag:
		return false, "unchanged on server (etag match)"
	case ok && serverETag != "" && serverETag != marker.ETag:
		return true, "changed on server (etag differs)"
	default:
		// No usable freshness signal — do not trust the cache blindly.
		return true, "server freshness could not be confirmed"
	}
}

// probeETag performs the cheap freshness check: a HEAD to the manifest endpoint,
// returning the server's ETag. (ok=false means the probe itself failed, e.g. the
// server is unreachable or does not support HEAD — the caller then re-fetches,
// and the fetch's own error handling decides fall-back.)
func probeETag(opts ResolveOptions, marker cacheMarker) (etag string, ok bool) {
	// Reuse the fetch path's key + endpoint resolution via a HEAD request.
	et, err := HeadManifestETag(opts.FolderAbs, opts.Fetch)
	if err != nil {
		return "", false
	}
	return et, true
}

func readCacheMarker(cacheDir string) (cacheMarker, bool) {
	// A cache is usable only if BOTH the manifest and the marker are present.
	if _, err := os.Stat(filepath.Join(cacheDir, "manifest.json")); err != nil {
		return cacheMarker{}, false
	}
	raw, err := os.ReadFile(filepath.Join(cacheDir, cacheMarkerName))
	if err != nil {
		// Manifest present but no marker: treat as present-but-unverifiable so the
		// caller re-fetches (and then writes a marker).
		return cacheMarker{}, true
	}
	var m cacheMarker
	if err := json.Unmarshal(raw, &m); err != nil {
		return cacheMarker{}, true
	}
	return m, true
}

func writeCacheMarker(cacheDir string, m cacheMarker, opts ResolveOptions) {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		opts.warnf("could not encode cache marker: %v", err)
		return
	}
	if err := os.WriteFile(filepath.Join(cacheDir, cacheMarkerName), raw, 0o644); err != nil {
		opts.warnf("could not write cache marker %s: %v", filepath.Join(cacheDir, cacheMarkerName), err)
	}
}
