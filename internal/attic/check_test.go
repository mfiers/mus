package attic

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The real 1908 fixture's data folder is not on this machine, so manifest-level
// and bundle-integrity gates are tested with SkipDiskScan. Disk reconciliation
// gets its own synthetic folder below.

func TestCheck_DraftRefused(t *testing.T) {
	m, err := Load(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	// The 1908 fixture is draft=true, final=false — must fail.
	rep, err := Check(m, CheckOptions{SkipDiskScan: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() {
		t.Fatal("draft manifest passed check, want FAIL")
	}
	if !hasProblem(rep, "draft") || !hasProblem(rep, "not final") {
		t.Errorf("want draft + not-final problems, got:\n%s", rep.Summary())
	}
}

func TestCheck_BundleIntegrityPasses(t *testing.T) {
	m, err := Load(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Check(m, CheckOptions{SkipDiskScan: true})
	if err != nil {
		t.Fatal(err)
	}
	// The bundle files are genuine, so there must be NO bundle-integrity problem
	// (the only failures should be draft/final, which are unrelated).
	for _, p := range rep.Problems {
		if strings.Contains(p, "bundle file") {
			t.Errorf("unexpected bundle-integrity problem: %s", p)
		}
	}
	if rep.UploadUnits != 55 || rep.DeleteUnits != 2 {
		t.Errorf("tallies: upload=%d delete=%d, want 55/2", rep.UploadUnits, rep.DeleteUnits)
	}
	// Per-action file tallies: the 55 upload units expand to many files (the
	// summary reports files, not units), so UploadFiles must exceed the unit count.
	if rep.UploadFiles < rep.UploadUnits {
		t.Errorf("UploadFiles=%d should be >= UploadUnits=%d (dir units hold many files)", rep.UploadFiles, rep.UploadUnits)
	}
	if rep.UploadFiles+rep.RmFiles+rep.DeleteFiles != rep.TotalFiles {
		t.Errorf("per-action file counts (%d+%d+%d) != TotalFiles %d",
			rep.UploadFiles, rep.RmFiles, rep.DeleteFiles, rep.TotalFiles)
	}
	// The summary must not mislead with unit counts; it reports files per action.
	sum := rep.Summary()
	if !strings.Contains(sum, ActionUpload.Label()+":") || !strings.Contains(sum, "files") {
		t.Errorf("summary missing per-action file lines:\n%s", sum)
	}
}

func TestCheck_BundleTamperDetected(t *testing.T) {
	// Copy the fixture, corrupt one bundle file, expect a bundle-integrity fail.
	tmp := copyFixture(t)
	actions := filepath.Join(tmp, "actions.tsv")
	data, _ := os.ReadFile(actions)
	if err := os.WriteFile(actions, append(data, []byte("\n# tampered\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Load(tmp)
	if err != nil {
		// Appending a malformed line may trip the TSV parser first; that's also a
		// valid "tamper detected". Accept either signal.
		if strings.Contains(err.Error(), "actions.tsv") {
			return
		}
		t.Fatal(err)
	}
	rep, err := Check(m, CheckOptions{SkipDiskScan: true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasProblem(rep, "actions.tsv") {
		t.Errorf("tampered actions.tsv not detected:\n%s", rep.Summary())
	}
}

func TestCheck_RemoveRequiresChecksums(t *testing.T) {
	tmp := copyFixture(t)
	// Flip checksums to false in the copied manifest.json.
	mj := filepath.Join(tmp, "manifest.json")
	data, _ := os.ReadFile(mj)
	patched := strings.Replace(string(data), `"checksums": true`, `"checksums": false`, 1)
	if patched == string(data) {
		t.Fatal("could not patch checksums flag")
	}
	if err := os.WriteFile(mj, []byte(patched), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Load(tmp)
	if err != nil {
		t.Fatal(err)
	}
	rep, _ := Check(m, CheckOptions{SkipDiskScan: true, ForRemove: true})
	if !hasProblem(rep, "checksums=false") {
		t.Errorf("--remove with checksums=false not refused:\n%s", rep.Summary())
	}
}

// TestCheck_DiskReconciliation builds a tiny real folder matching a hand-made
// manifest and exercises the unchanged / new-file / missing-file paths.
func TestCheck_DiskReconciliation(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "hello")
	writeFile(t, filepath.Join(root, "sub", "b.txt"), "world")

	m := manifestForFolder(t, root, "a.txt", "sub/b.txt")

	// All match -> pass (disk scan on).
	rep, err := Check(m, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("clean folder failed check:\n%s", rep.Summary())
	}

	// Add an un-manifested file -> fail.
	writeFile(t, filepath.Join(root, "surprise.txt"), "x")
	rep, _ = Check(m, CheckOptions{})
	if !hasProblem(rep, "not in manifest") {
		t.Errorf("new file not flagged:\n%s", rep.Summary())
	}
	os.Remove(filepath.Join(root, "surprise.txt"))

	// Remove a manifested file -> fail.
	os.Remove(filepath.Join(root, "a.txt"))
	rep, _ = Check(m, CheckOptions{})
	if !hasProblem(rep, "missing on disk") {
		t.Errorf("missing file not flagged:\n%s", rep.Summary())
	}
}

// TestCheck_SignpostNamesAsManifestUnits pins the moam 1908 bug: README.md and
// mus.cfg are legitimate `upload` units in that harvest. They must be reconciled
// as ordinary data files — present+unchanged passes — NOT skipped by the
// signpost tolerance and then wrongly reported "missing on disk".
func TestCheck_SignpostNamesAsManifestUnits(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "README.md"), "# project front page")
	writeFile(t, filepath.Join(root, "mus.cfg"), "data_project=Hou2019\n")
	writeFile(t, filepath.Join(root, "data.bin"), "payload")

	m := manifestForFolder(t, root, "README.md", "mus.cfg", "data.bin")

	rep, err := Check(m, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if hasProblem(rep, "missing on disk") {
		t.Errorf("manifested signpost-named file wrongly flagged missing:\n%s", rep.Summary())
	}
	if !rep.OK() {
		t.Fatalf("folder with manifested README.md/mus.cfg should pass:\n%s", rep.Summary())
	}

	// And they're still refused when actually absent.
	os.Remove(filepath.Join(root, "README.md"))
	rep, _ = Check(m, CheckOptions{})
	if !hasProblem(rep, "missing on disk") {
		t.Errorf("absent manifested README.md must be flagged:\n%s", rep.Summary())
	}
}

// --- helpers ---------------------------------------------------------------

func hasProblem(r *CheckReport, substr string) bool {
	for _, p := range r.Problems {
		if strings.Contains(p, substr) {
			return true
		}
	}
	return false
}

func copyFixture(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(fixtureDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(fixtureDir, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// manifestForFolder constructs an in-memory final manifest whose files.tsv rows
// match the given real files under root (size/mtime/inode/sha256 read from
// disk), with one upload unit per file. No bundle files_sha256 (so Check will
// note that) — tests that care pass SkipDiskScan or tolerate it; here we only
// assert the disk-reconciliation problems, so we seed files_sha256 empty and
// ignore that one note.
func manifestForFolder(t *testing.T, root string, rels ...string) *Manifest {
	t.Helper()
	m := &Manifest{
		FormatVersion: SupportedFormatVersion,
		Final:         true,
		Draft:         false,
		Checksums:     true,
		Root:          root,
		Reviewers: []Reviewer{{Name: "Test", ORCID: "x", Ready: struct {
			IsReady int    `json:"is_ready"`
			Created string `json:"created"`
		}{IsReady: 1}}},
		FilesSha256: map[string]string{}, // empty: Check adds one benign note
		ELN:         ELN{ExperimentID: "1", DataProject: "Test2024"},
	}
	for i, rel := range rels {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		fi, err := os.Lstat(abs)
		if err != nil {
			t.Fatal(err)
		}
		sha, err := fileSha256(abs)
		if err != nil {
			t.Fatal(err)
		}
		ino, _ := inodeOf(fi)
		unit := "u" + string(rune('0'+i))
		m.Actions = append(m.Actions, ActionRow{
			UnitID: unit, Action: ActionUpload, Path: rel, Kind: "file",
			FileCount: 1, Bytes: fi.Size(), DataProject: "Test2024", ELNExperimentID: "1",
		})
		m.Files = append(m.Files, FileRow{
			UnitID: unit, Path: rel, Size: fi.Size(),
			Mtime: fi.ModTime().Unix(), Inode: ino, Sha256: sha,
		})
	}
	return m
}
