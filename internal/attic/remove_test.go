package attic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRemovalBackend stands in for iron: Exists/Checksum from maps, and Download
// copies a pre-packed local tar (tarSource) into place so leg (c) stream-back
// runs against a REAL tar on a machine with no iron.
type fakeRemovalBackend struct {
	exists    map[string]bool
	checksums map[string]string
	tarSource string // local path of the real packed tar to serve on Download
	existsErr error
	checkErr  error
	dlErr     error
}

func (b *fakeRemovalBackend) Exists(_ context.Context, remote string) (bool, error) {
	if b.existsErr != nil {
		return false, b.existsErr
	}
	return b.exists[remote], nil
}
func (b *fakeRemovalBackend) Checksum(_ context.Context, remote string) (string, error) {
	if b.checkErr != nil {
		return "", b.checkErr
	}
	return b.checksums[remote], nil
}
func (b *fakeRemovalBackend) Download(_ context.Context, _, local string) error {
	if b.dlErr != nil {
		return b.dlErr
	}
	data, err := os.ReadFile(b.tarSource)
	if err != nil {
		return err
	}
	return os.WriteFile(local, data, 0o644)
}

// removalFixture builds a real folder with two upload files + one delete file, a
// matching manifest, a REAL packed tar (so leg (c) runs), and an UploadResult +
// fake backend whose checksum/download serve that tar.
func removalFixture(t *testing.T) (*Manifest, *UploadResult, *fakeRemovalBackend) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "keep", "a.txt"), "alpha")
	writeFile(t, filepath.Join(root, "keep", "b.txt"), "beta")
	writeFile(t, filepath.Join(root, "junk.lock"), "x")

	m := &Manifest{
		FormatVersion: SupportedFormatVersion,
		Final:         true,
		Checksums:     true,
		Root:          root,
		Archive:       "1908",
		ELN:           ELN{ExperimentID: "1", DataProject: "Test2024"},
	}
	add := func(unit string, action Action, rel string) {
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
		m.Actions = append(m.Actions, ActionRow{UnitID: unit, Action: action, Path: rel, Kind: "file"})
		m.Files = append(m.Files, FileRow{UnitID: unit, Path: rel, Size: fi.Size(),
			Mtime: fi.ModTime().Unix(), Inode: ino, Sha256: sha})
	}
	add("u0", ActionUpload, "keep/a.txt")
	add("u1", ActionUpload, "keep/b.txt")
	add("u2", ActionDelete, "junk.lock")

	// Pack a REAL tar from the upload units (outside root) so leg (c) verifies
	// actual bytes. Its whole-sha is what the remote checksum must echo.
	tarPath := filepath.Join(t.TempDir(), "1908.tar.gz")
	packed, err := PackUploadTar(m, tarPath)
	if err != nil {
		t.Fatal(err)
	}

	remoteTar := "/gbiomed/home/BADS/projects/2024/Test2024/1908.tar.gz"
	up := &UploadResult{
		RemoteTar: remoteTar,
		TarSha256: packed.TarSha256,
	}
	backend := &fakeRemovalBackend{
		exists:    map[string]bool{remoteTar: true},
		checksums: map[string]string{remoteTar: packed.TarSha256},
		tarSource: tarPath,
	}
	return m, up, backend
}

// removeOpts is the standard options for a happy-path removal in tests: ELN
// confirmed + leg (c) ON (real tar from the fixture).
func removeOpts(confirm func(RemovalClass, []RemovalItem, int64, string) bool) RemovalOptions {
	return RemovalOptions{Confirm: confirm, ELNConfirmed: true}
}

func alwaysYes(RemovalClass, []RemovalItem, int64, string) bool { return true }
func alwaysNo(RemovalClass, []RemovalItem, int64, string) bool  { return false }

func TestRemove_HappyPath(t *testing.T) {
	m, up, backend := removalFixture(t)
	groups, err := BuildRemovalGroups(m, up)
	if err != nil {
		t.Fatal(err)
	}
	res, err := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysYes))
	if err != nil {
		t.Fatal(err)
	}
	var removed int
	for _, r := range res {
		if len(r.Problems) != 0 {
			t.Errorf("group %s unexpected problems: %v", r.Group, r.Problems)
		}
		removed += len(r.Removed)
	}
	if removed != 3 {
		t.Fatalf("removed %d files, want 3", removed)
	}
	// All three gone.
	for _, rel := range []string{"keep/a.txt", "keep/b.txt", "junk.lock"} {
		if _, err := os.Lstat(filepath.Join(m.Root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("%s still present after removal (err=%v)", rel, err)
		}
	}
}

func TestRemove_TarChecksumMismatchWithholdsUploadGroup(t *testing.T) {
	m, up, backend := removalFixture(t)
	// Corrupt the remote checksum.
	backend.checksums[up.RemoteTar] = "0000000000000000000000000000000000000000000000000000000000000000"

	groups, _ := BuildRemovalGroups(m, up)
	res, err := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysYes))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Group == ClassUpload {
			if r.Verified {
				t.Error("upload group verified despite tar checksum mismatch")
			}
			if len(r.Removed) != 0 {
				t.Errorf("upload group removed %d files despite mismatch", len(r.Removed))
			}
		}
	}
	// The upload files must still be on disk; delete (independent group) may go.
	for _, rel := range []string{"keep/a.txt", "keep/b.txt"} {
		if _, err := os.Lstat(filepath.Join(m.Root, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s wrongly removed after a mismatch: %v", rel, err)
		}
	}
}

func TestRemove_MissingTarWithholdsUploadGroup(t *testing.T) {
	m, up, backend := removalFixture(t)
	backend.exists[up.RemoteTar] = false

	groups, _ := BuildRemovalGroups(m, up)
	res, _ := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysYes))
	for _, r := range res {
		if r.Group == ClassUpload && len(r.Removed) != 0 {
			t.Errorf("removed files although tar missing on ManGO")
		}
	}
	if _, err := os.Lstat(filepath.Join(m.Root, "keep", "a.txt")); err != nil {
		t.Errorf("a.txt removed although backup tar missing: %v", err)
	}
}

func TestRemove_ChangedLocalFileWithholdsWholeGroup(t *testing.T) {
	m, up, backend := removalFixture(t)
	// Mutate one upload file AFTER the manifest was built.
	if err := os.WriteFile(filepath.Join(m.Root, "keep", "b.txt"), []byte("CHANGED"), 0o644); err != nil {
		t.Fatal(err)
	}
	groups, _ := BuildRemovalGroups(m, up)
	res, _ := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysYes))

	for _, r := range res {
		if r.Group != ClassUpload {
			continue
		}
		if r.Verified {
			t.Error("upload group verified despite a changed member")
		}
		if len(r.Removed) != 0 {
			t.Errorf("removed %d files despite one changed member (must be all-or-nothing)", len(r.Removed))
		}
	}
	// a.txt is unchanged but must be WITHHELD because its group failed.
	if _, err := os.Lstat(filepath.Join(m.Root, "keep", "a.txt")); err != nil {
		t.Errorf("unchanged a.txt wrongly removed when sibling b.txt changed: %v", err)
	}
}

func TestRemove_DeclineKeepsFiles(t *testing.T) {
	m, up, backend := removalFixture(t)
	groups, _ := BuildRemovalGroups(m, up)
	res, _ := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysNo))
	for _, r := range res {
		if r.Verified && !r.Confirmed && len(r.Removed) != 0 {
			t.Errorf("removed files although operator declined")
		}
	}
	if _, err := os.Lstat(filepath.Join(m.Root, "keep", "a.txt")); err != nil {
		t.Errorf("a.txt removed although declined: %v", err)
	}
}

func TestRemove_NilConfirmRemovesNothing(t *testing.T) {
	m, up, backend := removalFixture(t)
	groups, _ := BuildRemovalGroups(m, up)
	res, _ := VerifyThenRemove(context.Background(), groups, backend, removeOpts(nil))
	for _, r := range res {
		if len(r.Removed) != 0 {
			t.Errorf("nil Confirm removed %d files — must default to decline", len(r.Removed))
		}
	}
}

func TestRemove_RmUnitRefused(t *testing.T) {
	m, up, backend := removalFixture(t)
	// Turn the delete unit into an rm unit: no verifiable remote object.
	for i := range m.Actions {
		if m.Actions[i].UnitID == "u2" {
			m.Actions[i].Action = ActionRm
		}
	}
	groups, _ := BuildRemovalGroups(m, up)
	res, _ := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysYes))
	var sawRm bool
	for _, r := range res {
		if r.Group == ClassRm {
			sawRm = true
			if r.Verified {
				t.Error("rm group verified — must be refused (no remote path to verify)")
			}
			if len(r.Removed) != 0 {
				t.Error("rm group removed files — must be refused")
			}
		}
	}
	if !sawRm {
		t.Fatal("no rm group produced")
	}
	if _, err := os.Lstat(filepath.Join(m.Root, "junk.lock")); err != nil {
		t.Errorf("rm-classified file wrongly removed: %v", err)
	}
}

func TestRemove_SymlinkNotFollowed(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "real.txt")
	writeFile(t, target, "payload")
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	fi, _ := os.Lstat(link)
	ino, _ := inodeOf(fi)
	m := &Manifest{
		FormatVersion: SupportedFormatVersion, Final: true, Checksums: true,
		Root: root, Archive: "1908", ELN: ELN{ExperimentID: "1", DataProject: "Test2024"},
		Actions: []ActionRow{{UnitID: "u0", Action: ActionDelete, Path: "link.txt", Kind: "file"}},
		Files:   []FileRow{{UnitID: "u0", Path: "link.txt", Mtime: fi.ModTime().Unix(), Inode: ino}}, // no sha, symlink
	}
	groups, _ := BuildRemovalGroups(m, nil)
	res, err := VerifyThenRemove(context.Background(), groups, &fakeRemovalBackend{}, RemovalOptions{Confirm: alwaysYes})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if len(r.Problems) != 0 {
			t.Errorf("symlink delete had problems: %v", r.Problems)
		}
	}
	// The LINK is gone; the TARGET it pointed at must be untouched.
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("symlink not removed (err=%v)", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("symlink target wrongly removed (followed the link!): %v", err)
	}
}

func TestRemove_BuildGroupsRefusesUploadWithoutResult(t *testing.T) {
	m, _, _ := removalFixture(t)
	if _, err := BuildRemovalGroups(m, nil); err == nil {
		t.Fatal("BuildRemovalGroups accepted upload units with no UploadResult")
	}
}

// TestRemove_ELNNotConfirmedWithholdsUpload: even with a perfect tar, the upload
// group is refused until the ELN section+sample are confirmed (design leg (c) tail).
func TestRemove_ELNNotConfirmedWithholdsUpload(t *testing.T) {
	m, up, backend := removalFixture(t)
	groups, _ := BuildRemovalGroups(m, up)
	// ELNConfirmed defaults to false here.
	res, _ := VerifyThenRemove(context.Background(), groups, backend,
		RemovalOptions{Confirm: alwaysYes})
	for _, r := range res {
		if r.Group == ClassUpload {
			if r.Verified {
				t.Error("upload group verified with ELN unconfirmed")
			}
			if len(r.Removed) != 0 {
				t.Error("removed upload files with ELN unconfirmed")
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(m.Root, "keep", "a.txt")); err != nil {
		t.Errorf("a.txt removed although ELN unconfirmed: %v", err)
	}
}

// TestRemove_LegC_TamperedTarMemberWithholds: leg (c) catches a tar whose member
// bytes differ from the manifest even though leg (b)'s object checksum "passes".
// This is exactly the failure an iron-checksum-only gate (legs a+b) would miss.
func TestRemove_LegC_TamperedTarMemberWithholds(t *testing.T) {
	m, up, backend := removalFixture(t)

	// Build a SECOND tar from a tampered copy of the folder: same paths, different
	// bytes for one member. Serve that as the "remote" tar while leg (b)'s checksum
	// map still returns the ORIGINAL (good) whole-sha — so only leg (c) can catch it.
	tamperRoot := t.TempDir()
	writeFile(t, filepath.Join(tamperRoot, "keep", "a.txt"), "alpha")
	writeFile(t, filepath.Join(tamperRoot, "keep", "b.txt"), "BETA-TAMPERED") // changed
	tm := &Manifest{
		FormatVersion: SupportedFormatVersion, Final: true, Checksums: true,
		Root: tamperRoot, Archive: "1908", ELN: m.ELN,
		Actions: []ActionRow{
			{UnitID: "u0", Action: ActionUpload, Path: "keep/a.txt", Kind: "file"},
			{UnitID: "u1", Action: ActionUpload, Path: "keep/b.txt", Kind: "file"},
		},
		Files: []FileRow{
			{UnitID: "u0", Path: "keep/a.txt"},
			{UnitID: "u1", Path: "keep/b.txt"},
		},
	}
	tamperTar := filepath.Join(t.TempDir(), "tampered.tar.gz")
	if _, err := PackUploadTar(tm, tamperTar); err != nil {
		t.Fatal(err)
	}
	backend.tarSource = tamperTar // leg (c) downloads the tampered tar
	// leg (b) checksum map is left as the good sha from the fixture, so it passes.

	groups, _ := BuildRemovalGroups(m, up)
	res, _ := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysYes))
	for _, r := range res {
		if r.Group != ClassUpload {
			continue
		}
		if r.Verified {
			t.Error("upload group verified despite a tampered tar member — leg (c) failed to catch it")
		}
		if len(r.Removed) != 0 {
			t.Error("removed files from a tampered tar — leg (c) did not withhold")
		}
		var sawLegC bool
		for _, p := range r.Problems {
			if strings.Contains(p, "member") && strings.Contains(p, "mismatch") {
				sawLegC = true
			}
		}
		if !sawLegC {
			t.Errorf("expected a leg (c) member-mismatch problem, got: %v", r.Problems)
		}
	}
	// Local files untouched.
	if _, err := os.Lstat(filepath.Join(m.Root, "keep", "a.txt")); err != nil {
		t.Errorf("a.txt wrongly removed when the remote tar was tampered: %v", err)
	}
}

// TestRemove_LegC_DownloadErrorWithholds: a failed stream-back is not a pass.
func TestRemove_LegC_DownloadErrorWithholds(t *testing.T) {
	m, up, backend := removalFixture(t)
	backend.dlErr = errTest
	groups, _ := BuildRemovalGroups(m, up)
	res, _ := VerifyThenRemove(context.Background(), groups, backend, removeOpts(alwaysYes))
	for _, r := range res {
		if r.Group == ClassUpload && len(r.Removed) != 0 {
			t.Error("removed files although the tar stream-back failed")
		}
	}
	if _, err := os.Lstat(filepath.Join(m.Root, "keep", "a.txt")); err != nil {
		t.Errorf("a.txt removed despite stream-back error: %v", err)
	}
}

func TestPruneEmptyDirs(t *testing.T) {
	root := t.TempDir()
	// keep/ had two files, both removed → should be pruned.
	// mix/ had one removed + one kept → must NOT be pruned.
	writeFile(t, filepath.Join(root, "mix", "kept.txt"), "stay")
	if err := os.MkdirAll(filepath.Join(root, "keep", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	// keep/ and keep/deep/ are now empty (their files are "removed").
	pruned := PruneEmptyDirs(root, []string{"keep/deep/a.txt", "keep/b.txt", "mix/gone.txt"})

	if _, err := os.Stat(filepath.Join(root, "keep")); !os.IsNotExist(err) {
		t.Errorf("empty keep/ not pruned (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(root, "mix")); err != nil {
		t.Errorf("mix/ wrongly pruned although it still holds kept.txt: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Errorf("root wrongly removed: %v", err)
	}
	// Deepest-first: keep/deep must be among the pruned, and keep too.
	var sawDeep, sawKeep bool
	for _, p := range pruned {
		if p == filepath.FromSlash("keep/deep") {
			sawDeep = true
		}
		if p == "keep" {
			sawKeep = true
		}
	}
	if !sawDeep || !sawKeep {
		t.Errorf("expected keep and keep/deep pruned, got %v", pruned)
	}
}

func TestWriteApplyLog(t *testing.T) {
	root := t.TempDir()
	fixed := func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) }
	results := []RemovalResult{
		{Group: ClassUpload, Removed: []string{"keep/b.txt", "keep/a.txt"}},
		{Group: ClassDelete, Removed: []string{"junk.lock"}},
		{Group: ClassRm, Skipped: []string{"ptr.dat"}},
	}
	path, err := WriteApplyLog(root, results, fixed)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	s := string(data)
	if !strings.HasPrefix(s, "timestamp\tgroup\toutcome\tpath\n") {
		t.Errorf("missing header:\n%s", s)
	}
	// Sorted within a group.
	if !strings.Contains(s, "2026-11-30T12:00:00Z\tupload\tremoved\tkeep/a.txt\n2026-11-30T12:00:00Z\tupload\tremoved\tkeep/b.txt\n") {
		t.Errorf("upload rows not sorted/present:\n%s", s)
	}
	if !strings.Contains(s, "rm\tkept\tptr.dat") {
		t.Errorf("kept row missing:\n%s", s)
	}
	// Append on a second run.
	if _, err := WriteApplyLog(root, results, fixed); err != nil {
		t.Fatal(err)
	}
	data2, _ := os.ReadFile(path)
	if strings.Count(string(data2), "timestamp\tgroup") != 1 {
		t.Errorf("header written twice on append:\n%s", string(data2))
	}
}
