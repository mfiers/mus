package attic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// resolveFixture builds a keys dir + folder + a server that serves the manifest
// zip (with a settable ETag) on GET and the same ETag on HEAD.
type resolveFixture struct {
	keysDir    string
	folderRoot string
	key        string
	server     *httptest.Server
	etag      string // current server etag (settable between calls)
	getCount  int    // full downloads (200)
	condCount int    // conditional GETs answered 304
	// failGet forces an error on a full download, for the fallback tests.
	failGet bool
}

func newResolveFixture(t *testing.T, etag string) *resolveFixture {
	t.Helper()
	tmp := t.TempDir()
	keysDir := filepath.Join(tmp, "keys")
	folderRoot := filepath.Join(tmp, "data", "1908.proteomics")
	if err := os.MkdirAll(keysDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(folderRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	key := "deadbeefcafe0123"
	keySha := sha256Hex(key)
	kf := KeyFile{Root: folderRoot, Key: key, Archives: []string{"1908"}}
	raw, _ := json.Marshal(kf)
	if err := os.WriteFile(filepath.Join(keysDir, "1908.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	fx := &resolveFixture{keysDir: keysDir, folderRoot: folderRoot, key: key, etag: etag}
	zipBody := makeManifestZipWrapped(t, keySha, "apply-attic-1908-root-2026_11_30T202406")
	fx.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// A conditional GET (If-None-Match) that matches the current etag → 304.
		if inm := r.Header.Get("If-None-Match"); inm != "" && fx.etag != "" && inm == fx.etag {
			fx.condCount++
			if fx.etag != "" {
				w.Header().Set("ETag", fx.etag)
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}
		// Otherwise a full download.
		fx.getCount++
		if fx.failGet {
			http.Error(w, "nope", http.StatusInternalServerError)
			return
		}
		if fx.etag != "" {
			w.Header().Set("ETag", fx.etag)
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Write(zipBody)
	}))
	t.Cleanup(fx.server.Close)
	return fx
}

func (fx *resolveFixture) resolveOpts() ResolveOptions {
	return ResolveOptions{
		FolderAbs: fx.folderRoot,
		Fetch:     FetchOptions{BaseURL: fx.server.URL, KeysDir: fx.keysDir},
		Warnf:     func(string, ...any) {},
	}
}

func TestResolve_ManifestDirUsedVerbatim_NoNetwork(t *testing.T) {
	fx := newResolveFixture(t, "v1")
	// Pre-extract a bundle to a dir and pass it as ManifestDir.
	dir := filepath.Join(t.TempDir(), "explicit")
	res, err := Fetch(context.Background(), fx.folderRoot, FetchOptions{
		BaseURL: fx.server.URL, KeysDir: fx.keysDir, DestDir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	fx.getCount = 0
	fx.condCount = 0

	opts := fx.resolveOpts()
	opts.ManifestDir = res.Dir
	opts.FolderAbs = ""
	m, err := ResolveManifest(context.Background(), opts)
	if err != nil {
		t.Fatalf("ResolveManifest: %v", err)
	}
	if m.Archive != "1908" {
		t.Errorf("archive = %q", m.Archive)
	}
	if fx.getCount != 0 || fx.condCount != 0 {
		t.Errorf("--manifest-dir hit the network: get=%d cond=%d", fx.getCount, fx.condCount)
	}
}

func TestResolve_NoCacheFetches(t *testing.T) {
	fx := newResolveFixture(t, "v1")
	m, err := ResolveManifest(context.Background(), fx.resolveOpts())
	if err != nil {
		t.Fatalf("ResolveManifest: %v", err)
	}
	if m.Archive != "1908" {
		t.Errorf("archive = %q", m.Archive)
	}
	if fx.getCount != 1 {
		t.Errorf("expected 1 GET (fetch), got %d", fx.getCount)
	}
	// The cache + marker must now exist (manifest lives in a bundle subdir).
	cacheDir := filepath.Join(fx.folderRoot, CacheDirName)
	if _, err := locateManifestDir(cacheDir); err != nil {
		t.Errorf("manifest not cached: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, cacheMarkerName)); err != nil {
		t.Errorf("marker not written: %v", err)
	}
}

func TestResolve_EtagMatchUsesCache(t *testing.T) {
	fx := newResolveFixture(t, "v1")
	// First call populates the cache (GET).
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	gets := fx.getCount
	// Second call: server etag still v1 → conditional GET → 304 → no new download.
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	if fx.getCount != gets {
		t.Errorf("etag match should not re-download: gets went %d → %d", gets, fx.getCount)
	}
	if fx.condCount < 1 {
		t.Errorf("expected a conditional GET answered 304, got %d", fx.condCount)
	}
}

func TestResolve_EtagDiffersRefetches(t *testing.T) {
	fx := newResolveFixture(t, "v1")
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	gets := fx.getCount
	// Server moves to v2 → HEAD differs → re-fetch.
	fx.etag = "v2"
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	if fx.getCount != gets+1 {
		t.Errorf("etag change should re-fetch: gets went %d → %d (want +1)", gets, fx.getCount)
	}
}

func TestResolve_NoEtagAlwaysRefetches(t *testing.T) {
	// Server sends no ETag → freshness unverifiable → re-fetch every time.
	fx := newResolveFixture(t, "")
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	gets := fx.getCount
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	if fx.getCount != gets+1 {
		t.Errorf("no-etag should re-fetch: gets went %d → %d (want +1)", gets, fx.getCount)
	}
}

func TestResolve_RefreshForcesFetch(t *testing.T) {
	fx := newResolveFixture(t, "v1")
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	gets := fx.getCount
	opts := fx.resolveOpts()
	opts.Refresh = true
	if _, err := ResolveManifest(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if fx.getCount != gets+1 {
		t.Errorf("--refresh should re-fetch: gets went %d → %d (want +1)", gets, fx.getCount)
	}
}

func TestResolve_FetchFailsFallsBackToCacheWithWarning(t *testing.T) {
	fx := newResolveFixture(t, "")
	// Populate cache first (no etag, so next run will try to re-fetch).
	if _, err := ResolveManifest(context.Background(), fx.resolveOpts()); err != nil {
		t.Fatal(err)
	}
	// Now make the server fail GET; the resolver must fall back to the cache.
	fx.failGet = true
	var warnings []string
	opts := fx.resolveOpts()
	opts.Warnf = func(format string, args ...any) {
		warnings = append(warnings, format)
	}
	m, err := ResolveManifest(context.Background(), opts)
	if err != nil {
		t.Fatalf("expected cache fallback, got error: %v", err)
	}
	if m.Archive != "1908" {
		t.Errorf("archive = %q", m.Archive)
	}
	joined := strings.Join(warnings, " | ")
	if !strings.Contains(joined, "MAY BE STALE") {
		t.Errorf("expected a stale-cache warning, warnings: %s", joined)
	}
}

func TestResolve_FetchFailsNoCacheIsFatal(t *testing.T) {
	fx := newResolveFixture(t, "v1")
	fx.failGet = true
	_, err := ResolveManifest(context.Background(), fx.resolveOpts())
	if err == nil {
		t.Fatal("expected fatal error when fetch fails and no cache exists")
	}
}
