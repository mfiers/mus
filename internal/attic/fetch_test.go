package attic

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fetchFixture builds a temp keys dir with one key file rooted at folderRoot,
// and a test HTTP server serving a zip manifest whose retrieval_key_sha256
// matches that key. Returns the pieces a Fetch call needs.
type fetchFixture struct {
	keysDir    string
	folderRoot string
	key        string
	server     *httptest.Server
	// lastRequest captures what the server received, for request-shape assertions.
	lastArchive string
	lastFolder  string
	lastKey     string
}

func newFetchFixture(t *testing.T, archives []string, status int, bodyOverride []byte) *fetchFixture {
	t.Helper()
	tmp := t.TempDir()
	keysDir := filepath.Join(tmp, "keys")
	folderRoot := filepath.Join(tmp, "data", "sem")
	if err := os.MkdirAll(keysDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(folderRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	key := "deadbeefcafe0123"
	sum := sha256.Sum256([]byte(key))
	keySha := fmt.Sprintf("%x", sum[:])

	kf := KeyFile{
		Root:     folderRoot,
		Key:      key,
		Created:  "2026-11-30T00:00:00Z",
		Archives: archives,
	}
	raw, err := json.Marshal(kf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keysDir, "1908.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	zipBody := makeManifestZip(t, keySha)

	fx := &fetchFixture{keysDir: keysDir, folderRoot: folderRoot, key: key}
	fx.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.lastArchive = r.URL.Query().Get("archive")
		fx.lastFolder = r.URL.Query().Get("folder")
		fx.lastKey = r.Header.Get("X-Attic-Key")
		if status != http.StatusOK {
			w.WriteHeader(status)
			if bodyOverride != nil {
				w.Write(bodyOverride)
			}
			return
		}
		body := zipBody
		if bodyOverride != nil {
			body = bodyOverride
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Write(body)
	}))
	t.Cleanup(fx.server.Close)
	return fx
}

// makeManifestZip builds a minimal valid bundle zip: manifest.json (format 2,
// final) with the given retrieval_key_sha256, plus actions.tsv and files.tsv.
func makeManifestZip(t *testing.T, keySha string) []byte {
	t.Helper()
	manifest := map[string]any{
		"manifest_format_version": 2,
		"draft":                   false,
		"final":                   true,
		"archive":                 "1908",
		"retrieval_key_sha256":    keySha,
		"eln": map[string]any{
			"eln_experiment_id": "2020081",
			"data_project":      "Hou2019",
		},
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	writeZipFile(t, zw, "manifest.json", manifestRaw)
	writeZipFile(t, zw, "actions.tsv",
		[]byte("unit_id\taction\tpath\tkind\tfile_count\tbytes\tdata_project\teln_experiment_id\teln_experiment_name\tmessage\treason\n"))
	writeZipFile(t, zw, "files.tsv",
		[]byte("unit_id\tpath\tsize\tmtime\tinode\tsha256\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeZipFile(t *testing.T, zw *zip.Writer, name string, data []byte) {
	t.Helper()
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
}

func (fx *fetchFixture) opts(dest string) FetchOptions {
	return FetchOptions{
		BaseURL: fx.server.URL,
		KeysDir: fx.keysDir,
		DestDir: dest,
	}
}

func TestFetch_HappyPath(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908"}, http.StatusOK, nil)
	dest := filepath.Join(t.TempDir(), "out")

	res, err := Fetch(context.Background(), fx.folderRoot, fx.opts(dest))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Archive != "1908" {
		t.Errorf("archive = %q, want 1908", res.Archive)
	}
	if res.Folder != "." {
		t.Errorf("folder = %q, want . (root itself)", res.Folder)
	}
	if fx.lastKey != fx.key {
		t.Errorf("server saw key %q, want %q", fx.lastKey, fx.key)
	}
	if fx.lastArchive != "1908" {
		t.Errorf("server saw archive %q, want 1908", fx.lastArchive)
	}
	// The extracted bundle must be Load-able.
	m, err := Load(res.Dir)
	if err != nil {
		t.Fatalf("Load extracted bundle: %v", err)
	}
	if m.Archive != "1908" || !m.Final {
		t.Errorf("loaded manifest wrong: archive=%q final=%v", m.Archive, m.Final)
	}
}

func TestFetch_SubfolderRelativePath(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908"}, http.StatusOK, nil)
	sub := filepath.Join(fx.folderRoot, "1908.proteomics")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")

	_, err := Fetch(context.Background(), sub, fx.opts(dest))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if fx.lastFolder != "1908.proteomics" {
		t.Errorf("server saw folder %q, want 1908.proteomics", fx.lastFolder)
	}
}

func TestFetch_WrongKeyRejected(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908"}, http.StatusOK, nil)
	// Serve a bundle whose retrieval_key_sha256 is for a DIFFERENT key.
	otherSum := sha256.Sum256([]byte("a-different-key"))
	badZip := makeManifestZip(t, fmt.Sprintf("%x", otherSum[:]))
	fx.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Write(badZip)
	})
	dest := filepath.Join(t.TempDir(), "out")

	_, err := Fetch(context.Background(), fx.folderRoot, fx.opts(dest))
	if err == nil {
		t.Fatal("expected key-mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "retrieval-key mismatch") {
		t.Errorf("error = %v, want retrieval-key mismatch", err)
	}
	// Nothing must have been extracted.
	if _, statErr := os.Stat(filepath.Join(dest, "manifest.json")); statErr == nil {
		t.Error("manifest.json was extracted despite key mismatch")
	}
}

func TestFetch_401Unauthorized(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908"}, http.StatusUnauthorized, nil)
	_, err := Fetch(context.Background(), fx.folderRoot, fx.opts(""))
	if err == nil || !strings.Contains(err.Error(), "wrong or expired") {
		t.Fatalf("error = %v, want 401 wrong-key", err)
	}
}

func TestFetch_409NotReady(t *testing.T) {
	body := []byte(`{"detail":{"message":"reviewers pending","missing":["alice","bob"]}}`)
	fx := newFetchFixture(t, []string{"1908"}, http.StatusConflict, body)
	_, err := Fetch(context.Background(), fx.folderRoot, fx.opts(""))
	if err == nil {
		t.Fatal("expected 409 error")
	}
	if !strings.Contains(err.Error(), "reviewers pending") || !strings.Contains(err.Error(), "alice") {
		t.Errorf("error = %v, want message + missing list", err)
	}
}

func TestFetch_429RateLimited(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908"}, http.StatusTooManyRequests, nil)
	_, err := Fetch(context.Background(), fx.folderRoot, fx.opts(""))
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("error = %v, want rate-limited", err)
	}
}

func TestFetch_NoKeyCoversFolder(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908"}, http.StatusOK, nil)
	// A folder outside the key root.
	outside := t.TempDir()
	_, err := Fetch(context.Background(), outside, fx.opts(""))
	if err == nil || !strings.Contains(err.Error(), "no attic key") {
		t.Fatalf("error = %v, want no-key-covers", err)
	}
}

func TestFetch_MultiArchiveNeedsSelection(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908", "2001"}, http.StatusOK, nil)
	_, err := Fetch(context.Background(), fx.folderRoot, fx.opts(""))
	if err == nil || !strings.Contains(err.Error(), "pass --archive") {
		t.Fatalf("error = %v, want multi-archive selection required", err)
	}

	// With an explicit archive it succeeds.
	opts := fx.opts(filepath.Join(t.TempDir(), "out"))
	opts.Archive = "2001"
	res, err := Fetch(context.Background(), fx.folderRoot, opts)
	if err != nil {
		t.Fatalf("Fetch with --archive: %v", err)
	}
	if res.Archive != "2001" || fx.lastArchive != "2001" {
		t.Errorf("archive = %q / server saw %q, want 2001", res.Archive, fx.lastArchive)
	}
}

func TestFetch_MissingKeysDir(t *testing.T) {
	opts := FetchOptions{KeysDir: filepath.Join(t.TempDir(), "nonexistent")}
	_, err := Fetch(context.Background(), t.TempDir(), opts)
	if err == nil || !strings.Contains(err.Error(), "no attic keys directory") {
		t.Fatalf("error = %v, want missing-keys-dir", err)
	}
}

// makeManifestZipWrapped builds a bundle whose files are inside a named subdir,
// as the live attic site emits (apply-attic-…-root-<ts>/manifest.json).
func makeManifestZipWrapped(t *testing.T, keySha, subdir string) []byte {
	t.Helper()
	manifest := map[string]any{
		"manifest_format_version": 2,
		"draft":                   false,
		"final":                   true,
		"archive":                 "1908",
		"retrieval_key_sha256":    keySha,
	}
	manifestRaw, _ := json.Marshal(manifest)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	writeZipFile(t, zw, subdir+"/manifest.json", manifestRaw)
	writeZipFile(t, zw, subdir+"/actions.tsv",
		[]byte("unit_id\taction\tpath\tkind\tfile_count\tbytes\tdata_project\teln_experiment_id\teln_experiment_name\tmessage\treason\n"))
	writeZipFile(t, zw, subdir+"/files.tsv",
		[]byte("unit_id\tpath\tsize\tmtime\tinode\tsha256\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFetch_SubdirWrappedBundle(t *testing.T) {
	fx := newFetchFixture(t, []string{"1908"}, http.StatusOK, nil)
	keySha := sha256Hex(fx.key)
	wrapped := makeManifestZipWrapped(t, keySha, "apply-attic-1908-root-2026_11_30T202406")
	fx.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Write(wrapped)
	})
	dest := filepath.Join(t.TempDir(), "out")

	res, err := Fetch(context.Background(), fx.folderRoot, fx.opts(dest))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	// Dir must point INTO the subdir, not the extract root.
	if filepath.Base(res.Dir) != "apply-attic-1908-root-2026_11_30T202406" {
		t.Errorf("Dir = %q, want the bundle subdir", res.Dir)
	}
	if _, err := Load(res.Dir); err != nil {
		t.Fatalf("Load wrapped bundle: %v", err)
	}
}

func TestExtractZip_RefusesZipSlip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("../escape.txt")
	w.Write([]byte("pwn"))
	zw.Close()

	dest := t.TempDir()
	err := extractZip(buf.Bytes(), dest)
	if err == nil || !strings.Contains(err.Error(), "escapes destination") {
		t.Fatalf("error = %v, want zip-slip refusal", err)
	}
}

func TestVerifyRetrievalKey_NoManifestInBundle(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("notes.txt")
	w.Write([]byte("hi"))
	zw.Close()

	err := verifyRetrievalKey(buf.Bytes(), "anykey")
	if err == nil || !strings.Contains(err.Error(), "no manifest.json") {
		t.Fatalf("error = %v, want no-manifest refusal", err)
	}
}
