package attic

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// AtticBaseURL is the attic review site that emits apply manifests. Overridable
// for tests via FetchOptions.BaseURL.
const AtticBaseURL = "https://attic.fie.rs"

// KeyFile is one ~/.config/attic/keys/*.json file: the per-harvest retrieval
// key for one or more archives rooted at a folder. Written mode 0600 by the
// attic harvest tooling. Only load-bearing fields are modelled.
type KeyFile struct {
	// Root is the local folder the key authorises (the harvest root). A key
	// applies to DIR when Root is at or above realpath(DIR).
	Root string `json:"root"`
	// Key is the opaque retrieval secret sent as the X-Attic-Key header. Its
	// sha256 (over the hex text) must equal the manifest's retrieval_key_sha256.
	Key string `json:"key"`
	// Created is an informational timestamp.
	Created string `json:"created"`
	// Archives lists the archive ids this key covers. A folder's archive is one
	// of these (the exact selection is confirmed against the live endpoint).
	Archives []string `json:"archives"`

	// Path is the on-disk path this key file was read from (not in JSON), for
	// error messages.
	Path string `json:"-"`
}

// FetchResult records what a successful fetch produced.
type FetchResult struct {
	// Dir is the extracted manifest directory, ready for Load/Check/apply.
	Dir string
	// Archive and Folder are the (A, F) the manifest was fetched for.
	Archive string
	Folder  string
	// KeyFile is the key file that authorised the fetch.
	KeyFile string
	// Bytes is the size of the downloaded zip body.
	Bytes int64
	// ETag is the server's ETag for this manifest, if it sent one. Empty when the
	// server exposes no freshness signal. Used to decide re-fetch on later runs.
	ETag string
}

// FetchOptions configures fetch. All fields are optional; the zero value fetches
// the live site with the default HTTP client.
type FetchOptions struct {
	// BaseURL overrides the attic site (tests). Empty → AtticBaseURL.
	BaseURL string
	// KeysDir overrides ~/.config/attic/keys (tests). Empty → the default.
	KeysDir string
	// DestDir is where the bundle is extracted. Empty → a fresh temp dir.
	DestDir string
	// HTTPClient overrides the default client (tests). nil → a 60s client.
	HTTPClient *http.Client
	// Archive forces the archive id instead of inferring it from the key file.
	// Used when a key covers several archives; otherwise the single archive wins.
	Archive string
}

func (o FetchOptions) baseURL() string {
	if strings.TrimSpace(o.BaseURL) != "" {
		return strings.TrimRight(o.BaseURL, "/")
	}
	return AtticBaseURL
}

func (o FetchOptions) httpClient() *http.Client {
	if o.HTTPClient != nil {
		return o.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// Fetch downloads, verifies and extracts the apply manifest for folderAbs.
//
// Steps (doc/attic_apply_design.md "mus attic fetch"):
//  1. find the key file under KeysDir whose Root is at or above folderAbs
//     (longest match wins),
//  2. GET <base>/api/v1/manifest?archive=<A>&folder=<F> with X-Attic-Key,
//  3. on 200 verify sha256(key) == manifest.retrieval_key_sha256 BEFORE trusting
//     the bundle, then extract the zip to DestDir and return its path.
//
// folderAbs must be an absolute, symlink-resolved path (the caller resolves it).
// The (archive, folder) query wiring is marked provisional in the design and is
// confirmed against the live endpoint during the pilot; fetch errors therefore
// include the full request URL so a wrong param is visible immediately.
func Fetch(ctx context.Context, folderAbs string, opts FetchOptions) (*FetchResult, error) {
	keysDir := opts.KeysDir
	if keysDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home dir for attic keys: %w", err)
		}
		keysDir = filepath.Join(home, ".config", "attic", "keys")
	}

	keyFile, err := findKeyFile(keysDir, folderAbs)
	if err != nil {
		return nil, err
	}

	archive, err := pickArchive(keyFile, opts.Archive)
	if err != nil {
		return nil, err
	}

	// The folder param is the path relative to the key's Root (forward-slash),
	// matching how the site keyed the harvest. Root itself → ".".
	folderParam, err := folderRelToRoot(keyFile.Root, folderAbs)
	if err != nil {
		return nil, err
	}

	zipBody, nBytes, etag, err := getManifestZip(ctx, opts, keyFile.Key, archive, folderParam)
	if err != nil {
		return nil, err
	}

	// Verify the retrieval key against the manifest BEFORE extracting anything we
	// will trust. The key's sha256 (over its hex text) must equal the manifest's
	// recorded retrieval_key_sha256.
	if err := verifyRetrievalKey(zipBody, keyFile.Key); err != nil {
		return nil, err
	}

	destDir := opts.DestDir
	if destDir == "" {
		destDir, err = os.MkdirTemp("", "mus-attic-manifest-")
		if err != nil {
			return nil, fmt.Errorf("create manifest temp dir: %w", err)
		}
	} else if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("create manifest dir %s: %w", destDir, err)
	}

	if err := extractZip(zipBody, destDir); err != nil {
		return nil, fmt.Errorf("extract manifest bundle: %w", err)
	}

	// The site's zip wraps the bundle in a named subdirectory (e.g.
	// apply-attic-…-root-<ts>/manifest.json), so the manifest is not necessarily
	// at destDir/manifest.json. Locate the directory that actually holds it.
	manifestDir, err := locateManifestDir(destDir)
	if err != nil {
		return nil, err
	}

	return &FetchResult{
		Dir:     manifestDir,
		Archive: archive,
		Folder:  folderParam,
		KeyFile: keyFile.Path,
		Bytes:   nBytes,
		ETag:    etag,
	}, nil
}

// locateManifestDir returns the directory under extractRoot that contains
// manifest.json: extractRoot itself if present there, otherwise its single
// immediate subdirectory that contains it. It refuses an ambiguous bundle (no
// manifest.json anywhere, or more than one candidate subdir).
func locateManifestDir(extractRoot string) (string, error) {
	if fileExists(filepath.Join(extractRoot, "manifest.json")) {
		return extractRoot, nil
	}
	entries, err := os.ReadDir(extractRoot)
	if err != nil {
		return "", fmt.Errorf("read extracted bundle %s: %w", extractRoot, err)
	}
	var found []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sub := filepath.Join(extractRoot, e.Name())
		if fileExists(filepath.Join(sub, "manifest.json")) {
			found = append(found, sub)
		}
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("extracted bundle %s contains no manifest.json (searched its root and immediate subdirectories)", extractRoot)
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("extracted bundle %s has %d subdirectories with a manifest.json — ambiguous", extractRoot, len(found))
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// HeadManifestETag performs a cheap HEAD against the manifest endpoint for
// folderAbs and returns the server's ETag (empty if the server sends none). It
// resolves the key and endpoint exactly as Fetch does. An error means the probe
// could not be completed (unreachable, no key, HEAD unsupported); the caller
// then re-fetches rather than trusting a cache it cannot verify.
func HeadManifestETag(folderAbs string, opts FetchOptions) (string, error) {
	keysDir := opts.KeysDir
	if keysDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir for attic keys: %w", err)
		}
		keysDir = filepath.Join(home, ".config", "attic", "keys")
	}
	keyFile, err := findKeyFile(keysDir, folderAbs)
	if err != nil {
		return "", err
	}
	archive, err := pickArchive(keyFile, opts.Archive)
	if err != nil {
		return "", err
	}
	folderParam, err := folderRelToRoot(keyFile.Root, folderAbs)
	if err != nil {
		return "", err
	}

	reqURL := fmt.Sprintf("%s/api/v1/manifest?archive=%s&folder=%s",
		opts.baseURL(), urlQueryEscape(archive), urlQueryEscape(folderParam))
	req, err := http.NewRequest(http.MethodHead, reqURL, nil)
	if err != nil {
		return "", fmt.Errorf("build HEAD request: %w", err)
	}
	req.Header.Set("X-Attic-Key", keyFile.Key)

	resp, err := opts.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("HEAD %s: %w", reqURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HEAD %s returned HTTP %d", reqURL, resp.StatusCode)
	}
	return resp.Header.Get("ETag"), nil
}

// findKeyFile returns the key file under keysDir whose Root is at or above
// folderAbs, longest Root winning. folderAbs must be absolute+resolved.
func findKeyFile(keysDir, folderAbs string) (*KeyFile, error) {
	entries, err := os.ReadDir(keysDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no attic keys directory at %s — run the attic harvest first, or use --manifest-dir", keysDir)
		}
		return nil, fmt.Errorf("read attic keys dir %s: %w", keysDir, err)
	}

	var best *KeyFile
	var bestLen int
	var scanned int
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		scanned++
		path := filepath.Join(keysDir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read key file %s: %w", path, err)
		}
		var kf KeyFile
		if err := json.Unmarshal(raw, &kf); err != nil {
			return nil, fmt.Errorf("parse key file %s: %w", path, err)
		}
		kf.Path = path
		root := filepath.Clean(kf.Root)
		if root == "" {
			continue
		}
		if folderAbs == root || strings.HasPrefix(folderAbs, root+string(filepath.Separator)) {
			if len(root) > bestLen {
				best = &kf
				bestLen = len(root)
			}
		}
	}

	if best == nil {
		return nil, fmt.Errorf("no attic key in %s covers %s (scanned %d key file(s)) — is this the reviewed folder, and has its key been installed?", keysDir, folderAbs, scanned)
	}
	return best, nil
}

// pickArchive resolves which archive id to fetch. An explicit forced id wins (if
// the key covers it). Otherwise a single-archive key resolves unambiguously; a
// multi-archive key requires --archive.
func pickArchive(kf *KeyFile, forced string) (string, error) {
	if forced != "" {
		for _, a := range kf.Archives {
			if a == forced {
				return forced, nil
			}
		}
		return "", fmt.Errorf("key file %s does not cover archive %q (covers: %s)", kf.Path, forced, strings.Join(kf.Archives, ", "))
	}
	switch len(kf.Archives) {
	case 0:
		return "", fmt.Errorf("key file %s lists no archives", kf.Path)
	case 1:
		return kf.Archives[0], nil
	default:
		return "", fmt.Errorf("key file %s covers %d archives (%s) — pass --archive to choose one", kf.Path, len(kf.Archives), strings.Join(kf.Archives, ", "))
	}
}

// folderRelToRoot returns folderAbs relative to root, forward-slashed; the root
// itself maps to ".". Both are absolute+clean.
func folderRelToRoot(root, folderAbs string) (string, error) {
	rel, err := filepath.Rel(filepath.Clean(root), folderAbs)
	if err != nil {
		return "", fmt.Errorf("relate folder %s to key root %s: %w", folderAbs, root, err)
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("folder %s is outside key root %s", folderAbs, root)
	}
	return filepath.ToSlash(rel), nil
}

// getManifestZip performs the authenticated GET and returns the zip body. It maps
// the documented status codes to actionable errors and includes the request URL
// (without the secret) so a provisional param mismatch is debuggable live.
func getManifestZip(ctx context.Context, opts FetchOptions, key, archive, folder string) ([]byte, int64, string, error) {
	reqURL := fmt.Sprintf("%s/api/v1/manifest?archive=%s&folder=%s",
		opts.baseURL(), urlQueryEscape(archive), urlQueryEscape(folder))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, "", fmt.Errorf("build manifest request: %w", err)
	}
	req.Header.Set("X-Attic-Key", key)
	req.Header.Set("Accept", "application/zip")

	resp, err := opts.httpClient().Do(req)
	if err != nil {
		return nil, 0, "", fmt.Errorf("GET %s: %w", reqURL, err)
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(resp.Body)

	switch resp.StatusCode {
	case http.StatusOK:
		if readErr != nil {
			return nil, 0, "", fmt.Errorf("read manifest body from %s: %w", reqURL, readErr)
		}
		return body, int64(len(body)), resp.Header.Get("ETag"), nil
	case http.StatusUnauthorized:
		return nil, 0, "", fmt.Errorf("attic rejected the key (401) for %s — wrong or expired retrieval key", reqURL)
	case http.StatusConflict:
		return nil, 0, "", conflictError(reqURL, body)
	case http.StatusTooManyRequests:
		return nil, 0, "", fmt.Errorf("attic rate limited (429) for %s — retry later", reqURL)
	default:
		return nil, 0, "", fmt.Errorf("attic returned HTTP %d for %s: %s",
			resp.StatusCode, reqURL, snippet(body))
	}
}

// conflictError parses the 409 "project not ready" body: {detail:{message, missing[]}}.
func conflictError(reqURL string, body []byte) error {
	var parsed struct {
		Detail struct {
			Message string   `json:"message"`
			Missing []string `json:"missing"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("project not ready (409) for %s: %s", reqURL, snippet(body))
	}
	msg := parsed.Detail.Message
	if msg == "" {
		msg = "project not ready"
	}
	if len(parsed.Detail.Missing) > 0 {
		return fmt.Errorf("project not ready (409): %s — missing: %s", msg, strings.Join(parsed.Detail.Missing, ", "))
	}
	return fmt.Errorf("project not ready (409): %s", msg)
}

// verifyRetrievalKey checks sha256(key hex text) == manifest.retrieval_key_sha256
// from the manifest.json inside the zip, before any extraction is trusted. A
// mismatch means the bundle was not issued for this key.
func verifyRetrievalKey(zipBody []byte, key string) error {
	zr, err := zip.NewReader(bytes.NewReader(zipBody), int64(len(zipBody)))
	if err != nil {
		return fmt.Errorf("open manifest zip: %w", err)
	}
	var manifestRaw []byte
	for _, f := range zr.File {
		if filepath.Base(f.Name) == "manifest.json" {
			rc, err := f.Open()
			if err != nil {
				return fmt.Errorf("open manifest.json in bundle: %w", err)
			}
			manifestRaw, err = io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return fmt.Errorf("read manifest.json in bundle: %w", err)
			}
			break
		}
	}
	if manifestRaw == nil {
		return fmt.Errorf("bundle has no manifest.json — refusing to trust it")
	}
	var m struct {
		RetrievalKeySha256 string `json:"retrieval_key_sha256"`
	}
	if err := json.Unmarshal(manifestRaw, &m); err != nil {
		return fmt.Errorf("parse manifest.json for key check: %w", err)
	}
	if m.RetrievalKeySha256 == "" {
		return fmt.Errorf("bundle manifest has no retrieval_key_sha256 — cannot verify the key; refusing")
	}
	sum := sha256.Sum256([]byte(key))
	got := fmt.Sprintf("%x", sum[:])
	if !strings.EqualFold(got, strings.TrimSpace(m.RetrievalKeySha256)) {
		return fmt.Errorf("retrieval-key mismatch: sha256(key)=%s but manifest records %s — this bundle was not issued for this key",
			got, m.RetrievalKeySha256)
	}
	return nil
}

// extractZip writes every zip member under destDir, refusing any path that would
// escape destDir (zip-slip). Directories are created; regular files written 0644.
func extractZip(zipBody []byte, destDir string) error {
	zr, err := zip.NewReader(bytes.NewReader(zipBody), int64(len(zipBody)))
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	cleanDest := filepath.Clean(destDir)
	// Extract files in a deterministic order (helps reproducibility of errors).
	files := append([]*zip.File(nil), zr.File...)
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	for _, f := range files {
		target := filepath.Join(cleanDest, filepath.FromSlash(f.Name))
		// zip-slip guard: the cleaned target must stay within destDir.
		if target != cleanDest && !strings.HasPrefix(target, cleanDest+string(filepath.Separator)) {
			return fmt.Errorf("zip entry %q escapes destination", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("mkdir %s: %w", target, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("mkdir parent of %s: %w", target, err)
		}
		if err := writeZipEntry(f, target); err != nil {
			return err
		}
	}
	return nil
}

func writeZipEntry(f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("open zip entry %s: %w", f.Name, err)
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", target, err)
	}
	// Bound the copy to the declared uncompressed size to avoid a decompression
	// bomb writing unbounded bytes.
	limit := int64(f.UncompressedSize64) + 1
	written, err := io.Copy(out, io.LimitReader(rc, limit))
	closeErr := out.Close()
	if err != nil {
		return fmt.Errorf("write %s: %w", target, err)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", target, closeErr)
	}
	if written > int64(f.UncompressedSize64) {
		return fmt.Errorf("zip entry %s larger than its declared size — refusing", f.Name)
	}
	return nil
}

// urlQueryEscape escapes a query value. Kept local so the escaping is obvious at
// the call site (archive and folder may contain dots and slashes).
func urlQueryEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == '~':
			b.WriteRune(r)
		default:
			for _, by := range []byte(string(r)) {
				fmt.Fprintf(&b, "%%%02X", by)
			}
		}
	}
	return b.String()
}

// snippet returns a short, single-line preview of a response body for errors.
func snippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	if s == "" {
		return "(empty body)"
	}
	return s
}
