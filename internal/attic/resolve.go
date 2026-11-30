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
	// ManifestDir is the extracted directory holding manifest.json, relative to
	// the cache dir (the site wraps the bundle in a timestamped subdirectory).
	ManifestDir string `json:"manifest_dir"`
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
//   - Otherwise it uses <FolderAbs>/.attic as the cache. When a cache with a
//     recorded ETag exists (and --refresh is not set), it does ONE conditional
//     GET (If-None-Match): the server answers 304 if the cache is current (use
//     it, no download) or 200 with the fresh manifest otherwise. Without a cached
//     ETag, or with --refresh, it does an unconditional fetch (warning it may
//     take a while).
//   - If the fetch fails but a cache exists, it falls back to the cache with a
//     loud "MAY BE STALE" warning. A fetch failure with no cache is fatal.
func ResolveManifest(ctx context.Context, opts ResolveOptions) (*Manifest, error) {
	if opts.ManifestDir != "" {
		return Load(opts.ManifestDir)
	}
	if opts.FolderAbs == "" {
		return nil, fmt.Errorf("ResolveManifest: FolderAbs is required when ManifestDir is empty")
	}

	cacheDir := filepath.Join(opts.FolderAbs, CacheDirName)
	marker, haveCache := readCacheMarker(cacheDir)

	// Build the fetch: conditional when we have a cached ETag and are not forcing
	// a refresh, unconditional otherwise.
	fetchOpts := opts.Fetch
	conditional := haveCache && marker.ETag != "" && !opts.Refresh
	if conditional {
		fetchOpts.IfNoneMatch = marker.ETag
		opts.warnf("checking attic manifest for %s (cached; will download only if changed)…", opts.FolderAbs)
	} else {
		opts.warnf("fetching attic manifest for %s — this may take a while…", opts.FolderAbs)
	}

	// Fetch into a sibling staging dir, NOT the cache: an existing good cache must
	// survive a failed fetch. Only on a 200 do we swap the fresh bundle in.
	staging, err := os.MkdirTemp(filepath.Dir(cacheDir), CacheDirName+".staging-")
	if err != nil {
		return nil, fmt.Errorf("create staging dir for attic fetch: %w", err)
	}
	defer os.RemoveAll(staging)
	fetchOpts.DestDir = staging

	res, fetchErr := Fetch(ctx, opts.FolderAbs, fetchOpts)
	if fetchErr != nil {
		if haveCache {
			if dir, derr := cachedManifestDir(cacheDir, marker); derr == nil {
				opts.warnf("fetch failed (%v) — FALLING BACK to the cached manifest in %s, which MAY BE STALE", fetchErr, dir)
				return Load(dir)
			}
		}
		return nil, fmt.Errorf("fetch attic manifest: %w", fetchErr)
	}

	// 304: the cache is current. Use it (nothing was downloaded).
	if res.NotModified {
		dir, derr := cachedManifestDir(cacheDir, marker)
		if derr == nil {
			opts.warnf("attic manifest unchanged — using cache in %s", dir)
			return Load(dir)
		}
		// 304 but the cache vanished under us: re-fetch unconditionally.
		opts.warnf("server said unchanged but the cache is unusable (%v) — re-fetching", derr)
		fetchOpts.IfNoneMatch = ""
		res, fetchErr = Fetch(ctx, opts.FolderAbs, fetchOpts)
		if fetchErr != nil {
			return nil, fmt.Errorf("re-fetch after lost cache: %w", fetchErr)
		}
	}

	// 200: a fresh bundle is in staging. Clear the old cache and move it in.
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir %s: %w", cacheDir, err)
	}
	clearCacheExtractions(cacheDir, opts)
	relInStaging, _ := filepath.Rel(staging, res.Dir)
	cachedDir := filepath.Join(cacheDir, relInStaging)
	if err := os.Rename(res.Dir, cachedDir); err != nil {
		// Rename can fail across filesystems; load from staging this run (the
		// cache just won't be populated).
		opts.warnf("could not move fetched bundle into cache (%v) — using it from staging this run", err)
		cachedDir = res.Dir
	}

	// Record what we fetched — including the extracted manifest dir relative to
	// the cache and the ETag — so the next run can do a conditional GET.
	relDir, relErr := filepath.Rel(cacheDir, cachedDir)
	if relErr != nil {
		relDir = cachedDir
	}
	writeCacheMarker(cacheDir, cacheMarker{
		Archive:     res.Archive,
		Folder:      res.Folder,
		FetchedAt:   opts.now().UTC().Format(time.RFC3339),
		ETag:        res.ETag,
		ManifestDir: filepath.ToSlash(relDir),
	}, opts)

	return Load(cachedDir)
}

// cachedManifestDir returns the directory holding the cached manifest.json. It
// prefers the marker's recorded ManifestDir, then re-locates it under cacheDir
// (handles a marker written before ManifestDir existed, or a hand-placed cache).
func cachedManifestDir(cacheDir string, marker cacheMarker) (string, error) {
	if marker.ManifestDir != "" {
		cand := marker.ManifestDir
		if !filepath.IsAbs(cand) {
			cand = filepath.Join(cacheDir, filepath.FromSlash(marker.ManifestDir))
		}
		if fileExists(filepath.Join(cand, "manifest.json")) {
			return cand, nil
		}
	}
	return locateManifestDir(cacheDir)
}

// clearCacheExtractions removes everything in cacheDir except the marker file, so
// a fresh extraction does not accumulate alongside stale timestamped subdirs.
func clearCacheExtractions(cacheDir string, opts ResolveOptions) {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return // dir may not exist yet; nothing to clear
	}
	for _, e := range entries {
		if e.Name() == cacheMarkerName {
			continue
		}
		if err := os.RemoveAll(filepath.Join(cacheDir, e.Name())); err != nil {
			opts.warnf("could not clear stale cache entry %s: %v", e.Name(), err)
		}
	}
}

func readCacheMarker(cacheDir string) (cacheMarker, bool) {
	// A cache is usable only if an extracted manifest.json exists somewhere under
	// cacheDir (its root or a bundle subdir).
	if _, err := locateManifestDir(cacheDir); err != nil {
		return cacheMarker{}, false
	}
	raw, err := os.ReadFile(filepath.Join(cacheDir, cacheMarkerName))
	if err != nil {
		// Extraction present but no marker: treat as present-but-unverifiable so
		// the caller re-fetches (and then writes a marker).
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
