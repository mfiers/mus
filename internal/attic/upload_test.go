package attic

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codeberg.org/mfiers/mus/internal/sidecar"
)

// fakeBackend records every call and lets a test control checksum behaviour.
type fakeBackend struct {
	mkdirs    []string
	uploads   map[string]string // remote → local
	uploaded  map[string][]byte // remote → bytes actually uploaded
	avus      map[string]map[string]string
	chmods    []string
	exists    map[string]bool
	returnSum func(local []byte) string // compute what Checksum returns for an uploaded remote
	failOn    string                    // method name to force-fail ("upload", "checksum", ...)
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		uploads:  map[string]string{},
		uploaded: map[string][]byte{},
		avus:     map[string]map[string]string{},
		exists:   map[string]bool{},
	}
}

func (f *fakeBackend) Mkdir(ctx context.Context, remote string) error {
	if f.failOn == "mkdir" {
		return errTest
	}
	f.mkdirs = append(f.mkdirs, remote)
	f.exists[remote] = true
	return nil
}
func (f *fakeBackend) Exists(ctx context.Context, remote string) (bool, error) {
	return f.exists[remote], nil
}
func (f *fakeBackend) Upload(ctx context.Context, local, remote string) error {
	if f.failOn == "upload" {
		return errTest
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	f.uploads[remote] = local
	f.uploaded[remote] = data
	f.exists[remote] = true
	return nil
}
func (f *fakeBackend) Checksum(ctx context.Context, remote string) (string, error) {
	if f.failOn == "checksum" {
		return "", errTest
	}
	data, ok := f.uploaded[remote]
	if !ok {
		return "", errTest
	}
	if f.returnSum != nil {
		return f.returnSum(data), nil
	}
	sum := sha256.Sum256(data)
	// Default: return the canonical hex digest.
	return hexEncode(sum[:]), nil
}
func (f *fakeBackend) MetaSet(ctx context.Context, remote, key, value string) error {
	if f.failOn == "metaset" {
		return errTest
	}
	if f.avus[remote] == nil {
		f.avus[remote] = map[string]string{}
	}
	f.avus[remote][key] = value
	return nil
}
func (f *fakeBackend) Chmod(ctx context.Context, perm, ug, path string, recursive bool) error {
	if f.failOn == "chmod" {
		return errTest
	}
	f.chmods = append(f.chmods, perm+" "+ug+" "+path)
	return nil
}

var errTest = &testErr{}

type testErr struct{}

func (*testErr) Error() string { return "forced test failure" }

func hexEncode(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, c := range b {
		out[i*2] = hexdigits[c>>4]
		out[i*2+1] = hexdigits[c&0xf]
	}
	return string(out)
}

// uploadTestManifest builds a tiny real-on-disk folder + manifest for upload
// tests, returning the manifest rooted at a temp dir.
func uploadTestManifest(t *testing.T) *Manifest {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	writeFile(t, filepath.Join(root, "sub", "b.bin"), "beta beta")
	writeFile(t, filepath.Join(root, "junk~"), "trash")

	m := &Manifest{
		FormatVersion: SupportedFormatVersion, Final: true, Checksums: true,
		Archive: "arch1908", Root: root,
		ELN: ELN{DataProject: "Hou2019", ExperimentID: "2020081", ExperimentName: "Attic test"},
		Reviewers: []Reviewer{{Name: "Mark Fiers"}},
	}
	addUnit(m, "u1", ActionUpload, "a.txt", root)
	addUnit(m, "u2", ActionUpload, "sub/b.bin", root)
	addUnit(m, "u3", ActionDelete, "junk~", root)
	return m
}

func TestRunUpload_HappyPath(t *testing.T) {
	m := uploadTestManifest(t)
	plan, err := BuildPlan(m, "/gbiomed/home/BADS")
	if err != nil {
		t.Fatal(err)
	}
	backend := newFakeBackend()
	fixed := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	res, err := RunUpload(context.Background(), m, plan, backend, UploadOptions{
		WorkDir:    t.TempDir(),
		Group:      "BADS",
		UploadedBy: "u0089478",
		Now:        func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("RunUpload: %v", err)
	}

	// Uploaded to the right remote path.
	if _, ok := backend.uploads[plan.RemoteTar]; !ok {
		t.Fatalf("tar not uploaded to %s; uploads=%v", plan.RemoteTar, backend.uploads)
	}
	// Collection was created.
	if len(backend.mkdirs) == 0 || backend.mkdirs[0] != plan.RemoteDir {
		t.Errorf("mkdir = %v, want first = %s", backend.mkdirs, plan.RemoteDir)
	}
	// 2 upload members (delete-unit excluded).
	if res.MemberCount != 2 {
		t.Errorf("MemberCount = %d, want 2", res.MemberCount)
	}
	// Review AVUs stamped.
	av := backend.avus[plan.RemoteTar]
	if av["mus_attic_review"] != "true" || av["mus_attic_archive"] != "arch1908" {
		t.Errorf("review AVUs wrong: %v", av)
	}
	if av["mus_attic_reviewers"] != "Mark Fiers" {
		t.Errorf("reviewers AVU = %q, want 'Mark Fiers'", av["mus_attic_reviewers"])
	}
	if av["mus_attic_reviewed_at"] != "2026-11-27T10:00:00Z" {
		t.Errorf("reviewed_at AVU = %q", av["mus_attic_reviewed_at"])
	}
	// Group ACL stamped, no error.
	if res.GroupACLError != "" {
		t.Errorf("unexpected group ACL error: %s", res.GroupACLError)
	}
	if len(backend.chmods) != 1 {
		t.Errorf("chmods = %v, want 1 own BADS", backend.chmods)
	}

	// Signposts written in root.
	if _, err := os.Stat(res.MemberIndex); err != nil {
		t.Errorf("member index not written: %v", err)
	}
	if filepath.Dir(res.MemberIndex) != m.Root {
		t.Errorf("member index not in root: %s", res.MemberIndex)
	}
	// Sidecar readable and points at the remote tar.
	doc, err := sidecar.Read(res.SidecarPath)
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if doc.IRODS == nil || doc.IRODS.Path != plan.RemoteTar {
		t.Errorf("sidecar IRODS.Path = %v, want %s", doc.IRODS, plan.RemoteTar)
	}
	if doc.File.Sha256 != res.TarSha256 {
		t.Errorf("sidecar sha %s != result sha %s", doc.File.Sha256, res.TarSha256)
	}
	// The tar was NOT written inside root.
	if _, err := os.Stat(filepath.Join(m.Root, plan.TarBasename)); !os.IsNotExist(err) {
		t.Errorf("tar.gz leaked into root (should live in work dir)")
	}
}

func TestRunUpload_ChecksumMismatchFails(t *testing.T) {
	m := uploadTestManifest(t)
	plan, _ := BuildPlan(m, "/gbiomed/home/BADS")
	backend := newFakeBackend()
	backend.returnSum = func([]byte) string { return "deadbeef" } // wrong

	_, err := RunUpload(context.Background(), m, plan, backend, UploadOptions{WorkDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("want checksum mismatch error, got %v", err)
	}
}

func TestRunUpload_AcceptsUppercaseHexChecksum(t *testing.T) {
	m := uploadTestManifest(t)
	plan, _ := BuildPlan(m, "/gbiomed/home/BADS")
	backend := newFakeBackend()
	// Defensive: accept an uppercase hex digest (Mango returns lowercase, but
	// the comparison is case-insensitive so a mixed-case reply still matches).
	backend.returnSum = func(data []byte) string {
		sum := sha256.Sum256(data)
		return strings.ToUpper(hexEncode(sum[:]))
	}
	if _, err := RunUpload(context.Background(), m, plan, backend, UploadOptions{WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("uppercase hex checksum should match: %v", err)
	}
}

func TestRunUpload_GroupACLFailureNonFatal(t *testing.T) {
	m := uploadTestManifest(t)
	plan, _ := BuildPlan(m, "/gbiomed/home/BADS")
	backend := newFakeBackend()
	backend.failOn = "chmod"

	res, err := RunUpload(context.Background(), m, plan, backend, UploadOptions{WorkDir: t.TempDir(), Group: "BADS"})
	if err != nil {
		t.Fatalf("group ACL failure must not fail the upload: %v", err)
	}
	if res.GroupACLError == "" {
		t.Error("expected GroupACLError to be recorded")
	}
}

func TestRunUpload_UploadFailurePropagates(t *testing.T) {
	m := uploadTestManifest(t)
	plan, _ := BuildPlan(m, "/gbiomed/home/BADS")
	backend := newFakeBackend()
	backend.failOn = "upload"
	if _, err := RunUpload(context.Background(), m, plan, backend, UploadOptions{WorkDir: t.TempDir()}); err == nil {
		t.Fatal("upload failure must propagate")
	}
}

func TestChecksumsMatch(t *testing.T) {
	sum := sha256.Sum256([]byte("x"))
	hexStr := hexEncode(sum[:])
	cases := []struct {
		local, remote string
		want          bool
	}{
		{hexStr, hexStr, true},                     // Mango's actual form: lowercase hex
		{hexStr, strings.ToUpper(hexStr), true},    // case-insensitive
		{hexStr, "  " + hexStr + "\n", true},       // trimmed
		{hexStr, "deadbeef", false},                // real mismatch
		{hexStr, "", false},                        // empty
	}
	for _, c := range cases {
		if got := checksumsMatch(c.local, c.remote); got != c.want {
			t.Errorf("checksumsMatch(%q, %q) = %v, want %v", c.local, c.remote, got, c.want)
		}
	}
}
