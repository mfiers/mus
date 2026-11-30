package attic

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPackUploadTar_MembersAndSymlink(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "hello")
	writeFile(t, filepath.Join(root, "sub", "b.bin"), "world data")
	// a symlink member
	if err := os.Symlink("sub/b.bin", filepath.Join(root, "link_to_b")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	// a delete-unit file that must NOT be packed
	writeFile(t, filepath.Join(root, "junk~"), "ignore me")

	m := &Manifest{
		FormatVersion: SupportedFormatVersion, Final: true, Checksums: true, Root: root,
	}
	addUnit(m, "u1", ActionUpload, "a.txt", root)
	addUnit(m, "u2", ActionUpload, "sub/b.bin", root)
	addUnitSymlink(m, "u3", ActionUpload, "link_to_b")
	addUnit(m, "u4", ActionDelete, "junk~", root)

	dest := filepath.Join(t.TempDir(), "backup.tar.gz")
	res, err := PackUploadTar(m, dest)
	if err != nil {
		t.Fatalf("PackUploadTar: %v", err)
	}

	// 3 upload members, delete-unit file excluded.
	if len(res.Members) != 3 {
		t.Fatalf("members = %d, want 3 (delete unit excluded)", len(res.Members))
	}

	byPath := map[string]Member{}
	for _, mem := range res.Members {
		byPath[mem.Path] = mem
	}
	// a.txt sha matches direct hash.
	wantA := sha256Hex("hello")
	if byPath["a.txt"].Sha256 != wantA {
		t.Errorf("a.txt sha = %s, want %s", byPath["a.txt"].Sha256, wantA)
	}
	// symlink: no sha, link target recorded.
	ln := byPath["link_to_b"]
	if ln.Sha256 != "" || ln.Link != "sub/b.bin" {
		t.Errorf("symlink member = %+v, want empty sha + link sub/b.bin", ln)
	}

	// The tar's own sha is non-empty and the file matches it on re-read.
	reSha := fileShaHelper(t, dest)
	if reSha != res.TarSha256 {
		t.Errorf("tar sha mismatch: result %s, reread %s", res.TarSha256, reSha)
	}

	// Stream the tar back and verify every member sha + the embedded index.
	verifyTarMembers(t, dest, res)
}

func TestPackUploadTar_Deterministic(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "z.txt"), "zed")
	writeFile(t, filepath.Join(root, "a.txt"), "aaa")
	m := &Manifest{FormatVersion: 2, Final: true, Root: root}
	addUnit(m, "u1", ActionUpload, "z.txt", root)
	addUnit(m, "u2", ActionUpload, "a.txt", root)

	// Members are sorted by path regardless of unit order.
	res, err := PackUploadTar(m, filepath.Join(t.TempDir(), "t.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Members[0].Path != "a.txt" || res.Members[1].Path != "z.txt" {
		t.Errorf("members not sorted by path: %s, %s", res.Members[0].Path, res.Members[1].Path)
	}
}

// --- helpers ---------------------------------------------------------------

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func fileShaHelper(t *testing.T, path string) string {
	t.Helper()
	s, err := fileSha256(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func addUnit(m *Manifest, unit string, act Action, rel, root string) {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	fi, _ := os.Lstat(abs)
	var size int64
	if fi != nil {
		size = fi.Size()
	}
	m.Actions = append(m.Actions, ActionRow{UnitID: unit, Action: act, Path: rel, Kind: "file", FileCount: 1, Bytes: size})
	sha := ""
	if act != ActionDelete && fi != nil {
		sha, _ = fileSha256(abs)
	}
	m.Files = append(m.Files, FileRow{UnitID: unit, Path: rel, Size: size, Sha256: sha})
}

func addUnitSymlink(m *Manifest, unit string, act Action, rel string) {
	m.Actions = append(m.Actions, ActionRow{UnitID: unit, Action: act, Path: rel, Kind: "file", FileCount: 1})
	m.Files = append(m.Files, FileRow{UnitID: unit, Path: rel, Sha256: ""})
}

// verifyTarMembers streams the tar back, hashing each member, and checks against
// res.Members — this is the same content check `--remove` will perform.
func verifyTarMembers(t *testing.T, tarPath string, res *PackResult) {
	t.Helper()
	wantSha := map[string]string{}
	for _, mem := range res.Members {
		if mem.Sha256 != "" {
			wantSha[mem.Path] = mem.Sha256
		}
	}
	f, err := os.Open(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	sawIndex := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Ext(hdr.Name) == ".tsv" {
			sawIndex = true
			continue
		}
		if hdr.Typeflag == tar.TypeSymlink {
			continue
		}
		h := sha256.New()
		if _, err := io.Copy(h, tr); err != nil {
			t.Fatal(err)
		}
		got := hex.EncodeToString(h.Sum(nil))
		if want, ok := wantSha[hdr.Name]; ok && got != want {
			t.Errorf("member %s sha mismatch streamed %s vs index %s", hdr.Name, got, want)
		}
		delete(wantSha, hdr.Name)
	}
	if !sawIndex {
		t.Error("member index not found as a tar entry")
	}
	if len(wantSha) != 0 {
		t.Errorf("members not seen in tar: %v", wantSha)
	}
}
