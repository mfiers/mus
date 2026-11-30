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

func TestBuildBackupApplyLog_UploadUnitsOnly(t *testing.T) {
	m := &Manifest{
		Actions: []ActionRow{
			{UnitID: "u1", Action: ActionUpload, Path: "a.txt"},
			{UnitID: "u2", Action: ActionUpload, Path: "b.txt"},
			{UnitID: "d1", Action: ActionDelete, Path: "junk.lock"},
		},
	}
	up := &UploadResult{RemoteTar: "/zone/projects/2019/Hou2019/1908.tar.gz"}
	body := BuildBackupApplyLog(m, up)

	lines := strings.Split(strings.TrimSpace(body), "\n")
	if lines[0] != "unit_id\taction\tstatus\tirods_path" {
		t.Fatalf("header = %q", lines[0])
	}
	// Only the 2 upload units; delete unit excluded from the backup phase.
	if len(lines) != 3 {
		t.Fatalf("expected header + 2 rows, got %d lines: %v", len(lines), lines)
	}
	for _, ln := range lines[1:] {
		cols := strings.Split(ln, "\t")
		if cols[1] != "upload" || cols[2] != "done" {
			t.Errorf("row %q: want action=upload status=done", ln)
		}
		if cols[3] != up.RemoteTar {
			t.Errorf("row %q: want irods_path %q", ln, up.RemoteTar)
		}
	}
}

func TestBuildRemoveApplyLog_StatusesAndUnitLookup(t *testing.T) {
	m := &Manifest{
		Files: []FileRow{
			{UnitID: "u1", Path: "keep/a.txt"},
			{UnitID: "u1", Path: "keep/b.txt"},
			{UnitID: "d1", Path: "junk.lock"},
		},
	}
	results := []RemovalResult{
		{Group: ClassUpload, Verified: true, Confirmed: true,
			Removed: []string{"keep/a.txt", "keep/b.txt"}},
		{Group: ClassDelete, Verified: true, Confirmed: true,
			Removed: []string{"junk.lock"}},
	}
	body := BuildRemoveApplyLog(m, results)

	if !strings.HasPrefix(body, "unit_id\taction\tstatus\tirods_path\n") {
		t.Fatalf("bad header: %q", body)
	}
	// unit_id resolved from files table; both keep files map to u1 (deduped to one
	// done row per unit+status), junk.lock → d1.
	if !strings.Contains(body, "u1\tupload\tdone\t") {
		t.Errorf("missing u1 done row:\n%s", body)
	}
	if !strings.Contains(body, "d1\tdelete\tdone\t") {
		t.Errorf("missing d1 done row:\n%s", body)
	}
}

func TestBuildRemoveApplyLog_SkippedReported(t *testing.T) {
	m := &Manifest{Files: []FileRow{{UnitID: "u1", Path: "a.txt"}}}
	results := []RemovalResult{
		{Group: ClassUpload, Verified: false, Skipped: []string{"a.txt"}},
	}
	body := BuildRemoveApplyLog(m, results)
	if !strings.Contains(body, "u1\tupload\tskipped\t") {
		t.Errorf("withheld file should be 'skipped':\n%s", body)
	}
}

// applyLogServer stands up a fake apply-log endpoint with a settable status and a
// request counter, plus a key file so PostApplyLog resolves.
type applyLogServer struct {
	server     *httptest.Server
	keysDir    string
	folderRoot string
	calls      int
	status     int  // status to return (default 200)
	duplicate  bool // reflected into the 200 body
	lastBody   string
	lastPhase  string
}

func newApplyLogServer(t *testing.T) *applyLogServer {
	t.Helper()
	tmp := t.TempDir()
	keysDir := filepath.Join(tmp, "keys")
	folderRoot := filepath.Join(tmp, "data", "1908")
	os.MkdirAll(keysDir, 0o755)
	os.MkdirAll(folderRoot, 0o755)
	kf := KeyFile{Root: folderRoot, Key: "k", Archives: []string{"1908"}}
	raw, _ := json.Marshal(kf)
	os.WriteFile(filepath.Join(keysDir, "1908.json"), raw, 0o600)

	als := &applyLogServer{keysDir: keysDir, folderRoot: folderRoot, status: http.StatusOK}
	als.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		als.calls++
		als.lastPhase = r.URL.Query().Get("phase")
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		als.lastBody = string(buf)
		if als.status != http.StatusOK {
			w.WriteHeader(als.status)
			return
		}
		resp := ApplyLogResponse{Phase: als.lastPhase, Units: 2, Done: 2, Duplicate: als.duplicate}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(als.server.Close)
	return als
}

func (als *applyLogServer) opts() ApplyLogPostOptions {
	return ApplyLogPostOptions{
		FetchOptions: FetchOptions{BaseURL: als.server.URL, KeysDir: als.keysDir},
	}
}

func TestPostApplyLog_Success(t *testing.T) {
	als := newApplyLogServer(t)
	resp, err := PostApplyLog(context.Background(), als.folderRoot, PhaseBackup,
		"unit_id\taction\tstatus\n u1\tupload\tdone\n", als.opts())
	if err != nil {
		t.Fatalf("PostApplyLog: %v", err)
	}
	if resp.Done != 2 {
		t.Errorf("done = %d", resp.Done)
	}
	if als.lastPhase != "backup" {
		t.Errorf("phase = %q", als.lastPhase)
	}
	if als.calls != 1 {
		t.Errorf("calls = %d, want 1", als.calls)
	}
}

func TestPostApplyLog_DuplicateFlag(t *testing.T) {
	als := newApplyLogServer(t)
	als.duplicate = true
	resp, err := PostApplyLog(context.Background(), als.folderRoot, PhaseRemove, "unit_id\taction\tstatus\n", als.opts())
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Duplicate {
		t.Error("expected duplicate=true")
	}
}

func TestPostApplyLog_RetriesOn5xx(t *testing.T) {
	als := newApplyLogServer(t)
	als.status = http.StatusBadGateway // 502 → retriable
	opts := als.opts()
	opts.Retries = 2
	_, err := PostApplyLog(context.Background(), als.folderRoot, PhaseBackup, "unit_id\taction\tstatus\n", opts)
	if err == nil {
		t.Fatal("expected failure after retries")
	}
	// 1 initial + 2 retries = 3 attempts.
	if als.calls != 3 {
		t.Errorf("calls = %d, want 3 (1 + 2 retries)", als.calls)
	}
}

func TestPostApplyLog_NoRetryOn4xx(t *testing.T) {
	als := newApplyLogServer(t)
	als.status = http.StatusUnauthorized // 401 → permanent
	opts := als.opts()
	opts.Retries = 3
	_, err := PostApplyLog(context.Background(), als.folderRoot, PhaseBackup, "unit_id\taction\tstatus\n", opts)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("error = %v, want 401", err)
	}
	if als.calls != 1 {
		t.Errorf("calls = %d, want 1 (no retry on 4xx)", als.calls)
	}
}

func TestPostApplyLog_TooLargeRefusedLocally(t *testing.T) {
	als := newApplyLogServer(t)
	big := strings.Repeat("x", applyLogMaxBytes+1)
	_, err := PostApplyLog(context.Background(), als.folderRoot, PhaseBackup, big, als.opts())
	if err == nil || !strings.Contains(err.Error(), "over the") {
		t.Fatalf("error = %v, want local size refusal", err)
	}
	if als.calls != 0 {
		t.Errorf("oversized body should not hit the server, calls=%d", als.calls)
	}
}
