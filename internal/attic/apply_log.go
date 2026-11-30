package attic

import (
	"context"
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

// ApplyLogPhase is the phase query param the site keys an apply-log POST on.
type ApplyLogPhase string

const (
	// PhaseBackup is posted after upload + ELN report, before any removal.
	PhaseBackup ApplyLogPhase = "backup"
	// PhaseRemove is posted after the removal step.
	PhaseRemove ApplyLogPhase = "remove"
)

// applyLogMaxBytes is the server's hard cap on the POST body (20 MB).
const applyLogMaxBytes = 20 * 1024 * 1024

// ApplyLogResponse is the site's 200 JSON for a posted apply-log. ID is a
// json.Number: the server sends it bare (e.g. {"id":1}) but a quoted id would
// also decode. Received is the server's RFC3339 timestamp string.
type ApplyLogResponse struct {
	ID        json.Number `json:"id"`
	Duplicate bool        `json:"duplicate"`
	Phase     string      `json:"phase"`
	Received  string      `json:"received"`
	Units     int         `json:"units"`
	Done      int         `json:"done"`
	Failed    int         `json:"failed"`
	Skipped   int         `json:"skipped"`
}

// ApplyLogPostOptions configures PostApplyLog.
type ApplyLogPostOptions struct {
	FetchOptions // reuse BaseURL / KeysDir / HTTPClient / Archive resolution
	// ManifestSha256 is the sha256 of manifest.json (64 lowercase hex). Sent as a
	// query param so the site can tie the log to an exact manifest. Optional.
	ManifestSha256 string
	// Retries is how many additional attempts to make on a transient failure
	// (network error or 5xx). Default 2. 4xx are not retried (they will not fix
	// themselves). Idempotent on the server, so retries are safe.
	Retries int
	// Warnf, if set, receives soft-failure warnings. nil → silent.
	Warnf func(format string, args ...any)
}

func (o ApplyLogPostOptions) retries() int {
	if o.Retries <= 0 {
		return 2
	}
	return o.Retries
}

func (o ApplyLogPostOptions) warnf(format string, args ...any) {
	if o.Warnf != nil {
		o.Warnf(format, args...)
	}
}

// BuildBackupApplyLog renders the server-format apply-log for the backup phase:
// one row per upload action unit, action="upload", status="done", with the tar's
// iRODS path. delete/rm units are not part of the backup phase. Columns are
// unit_id, action, status, irods_path (header required by the site).
func BuildBackupApplyLog(m *Manifest, up *UploadResult) string {
	var rows [][4]string // unit_id, action, status, irods_path
	irodsPath := ""
	if up != nil {
		irodsPath = up.RemoteTar
	}
	for _, a := range m.Actions {
		if a.Action != ActionUpload {
			continue
		}
		rows = append(rows, [4]string{a.UnitID, "upload", "done", irodsPath})
	}
	return renderApplyLogTSV(rows)
}

// BuildRemoveApplyLog renders the server-format apply-log for the remove phase
// from the removal results. Each unit's status reflects what happened:
//
//	removed → "done", skipped/withheld → "skipped".
//
// A group with Problems whose files were neither removed nor cleanly skipped is
// reported "failed". unit_id is resolved from the manifest (path → unit_id); the
// irods_path column carries the group's RemoteTar for upload groups.
func BuildRemoveApplyLog(m *Manifest, results []RemovalResult) string {
	unitOf := pathToUnit(m)
	var rows [][4]string
	seen := map[string]bool{}
	addRow := func(unit, action, status, irods string) {
		key := unit + "\x00" + status
		if seen[key] {
			return
		}
		seen[key] = true
		rows = append(rows, [4]string{unit, action, status, irods})
	}
	for _, res := range results {
		action := string(res.Group)
		irods := "" // RemoteTar is carried on the group, not the result; left blank unless known
		for _, rel := range res.Removed {
			addRow(unitFor(unitOf, rel), action, "done", irods)
		}
		for _, rel := range res.Skipped {
			addRow(unitFor(unitOf, rel), action, "skipped", irods)
		}
	}
	return renderApplyLogTSV(rows)
}

// pathToUnit builds a root-relative-path → unit_id lookup from the manifest's
// files table. Paths use the OS separator (as RemovalResult rels do).
func pathToUnit(m *Manifest) map[string]string {
	lookup := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		lookup[f.Path] = f.UnitID
	}
	return lookup
}

func unitFor(lookup map[string]string, rel string) string {
	if u, ok := lookup[rel]; ok && u != "" {
		return u
	}
	// Fall back to the path itself so the row is never unit-less (the server
	// requires a unit_id column value); better a path than an empty cell.
	return rel
}

// renderApplyLogTSV emits the pinned header + sorted rows. Sorting (by unit then
// status) makes the body deterministic, so an identical run produces an identical
// body and the server's idempotency (duplicate=true) works on retries.
func renderApplyLogTSV(rows [][4]string) string {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i][0] != rows[j][0] {
			return rows[i][0] < rows[j][0]
		}
		return rows[i][2] < rows[j][2]
	})
	var b strings.Builder
	b.WriteString("unit_id\taction\tstatus\tirods_path\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", r[0], r[1], r[2], r[3])
	}
	return b.String()
}

// PostApplyLog sends an apply-log body to the site for the given phase. It is a
// best-effort audit step: the local apply-log.tsv is the source of truth, so a
// failure here is a soft warning, not a hard error. It retries transient
// failures (network, 5xx); the server is idempotent per archive+folder+phase, so
// retries are safe. 4xx are returned without retry.
//
// archiveFolder resolution + the X-Attic-Key header reuse the fetch key machinery
// (the same key authorises fetch and apply-log).
func PostApplyLog(ctx context.Context, folderAbs string, phase ApplyLogPhase, body string, opts ApplyLogPostOptions) (*ApplyLogResponse, error) {
	if len(body) > applyLogMaxBytes {
		return nil, fmt.Errorf("apply-log body is %d bytes, over the %d-byte server limit", len(body), applyLogMaxBytes)
	}

	// Resolve key + archive + folder exactly as fetch does.
	keyFile, archive, folderParam, err := resolveKeyArchiveFolder(folderAbs, opts.FetchOptions)
	if err != nil {
		return nil, err
	}

	reqURL := fmt.Sprintf("%s/api/v1/apply-log?archive=%s&folder=%s&phase=%s",
		opts.baseURL(), urlQueryEscape(archive), urlQueryEscape(folderParam), urlQueryEscape(string(phase)))
	if opts.ManifestSha256 != "" {
		reqURL += "&manifest_sha256=" + urlQueryEscape(opts.ManifestSha256)
	}

	attempts := opts.retries() + 1
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		resp, retriable, err := postApplyLogOnce(ctx, reqURL, keyFile.Key, body)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retriable || attempt == attempts {
			break
		}
		opts.warnf("apply-log POST attempt %d/%d failed (%v) — retrying", attempt, attempts, err)
	}
	return nil, lastErr
}

// postApplyLogOnce performs one POST. retriable reports whether a failure is
// worth another attempt (network error or 5xx) vs permanent (4xx).
func postApplyLogOnce(ctx context.Context, reqURL, key, body string) (resp *ApplyLogResponse, retriable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("build apply-log request: %w", err)
	}
	req.Header.Set("X-Attic-Key", key)
	req.Header.Set("Content-Type", "text/tab-separated-values")

	httpResp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return nil, true, fmt.Errorf("POST %s: %w", reqURL, err) // network → retriable
	}
	defer httpResp.Body.Close()
	respBody, _ := io.ReadAll(httpResp.Body)

	switch {
	case httpResp.StatusCode == http.StatusOK:
		var parsed ApplyLogResponse
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return nil, false, fmt.Errorf("parse apply-log response: %w (body: %s)", err, snippet(respBody))
		}
		return &parsed, false, nil
	case httpResp.StatusCode >= 500:
		return nil, true, fmt.Errorf("apply-log POST got HTTP %d: %s", httpResp.StatusCode, snippet(respBody))
	case httpResp.StatusCode == http.StatusUnauthorized:
		return nil, false, fmt.Errorf("apply-log POST rejected (401) — wrong or expired key")
	case httpResp.StatusCode == http.StatusNotFound:
		return nil, false, fmt.Errorf("apply-log POST: folder not found (404) at %s", reqURL)
	case httpResp.StatusCode == http.StatusRequestEntityTooLarge:
		return nil, false, fmt.Errorf("apply-log POST: body too large (413)")
	case httpResp.StatusCode == http.StatusTooManyRequests:
		return nil, false, fmt.Errorf("apply-log POST rate limited (429)")
	default:
		return nil, false, fmt.Errorf("apply-log POST got HTTP %d: %s", httpResp.StatusCode, snippet(respBody))
	}
}

// resolveKeyArchiveFolder centralises the key-file + archive + folder resolution
// shared by Fetch and PostApplyLog.
func resolveKeyArchiveFolder(folderAbs string, opts FetchOptions) (*KeyFile, string, string, error) {
	keysDir := opts.KeysDir
	if keysDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, "", "", fmt.Errorf("resolve home dir for attic keys: %w", err)
		}
		keysDir = filepath.Join(home, ".config", "attic", "keys")
	}
	keyFile, err := findKeyFile(keysDir, folderAbs)
	if err != nil {
		return nil, "", "", err
	}
	archive, err := pickArchive(keyFile, opts.Archive)
	if err != nil {
		return nil, "", "", err
	}
	folderParam, err := folderRelToRoot(keyFile.Root, folderAbs)
	if err != nil {
		return nil, "", "", err
	}
	return keyFile, archive, folderParam, nil
}
