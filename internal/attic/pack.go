package attic

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Member is one file packed into the backup tar, with the sha256 computed while
// packing. The member index TSV is the list of these.
type Member struct {
	UnitID string
	Path   string // relative to the manifest root, forward-slash
	Size   int64
	Sha256 string // empty for a symlink (stored as a link, not hashed)
	Link   string // target if this member is a symlink, else ""
}

// PackResult describes the produced tar.gz.
type PackResult struct {
	TarPath   string
	TarSize   int64
	TarSha256 string
	Members   []Member
}

// uploadMembers returns the files.tsv rows belonging to upload units, sorted by
// path for a stable archive. Delete-unit files are NOT packed (they are local
// junk, removed but never backed up). rm-unit files are not packed either (they
// are already on ManGO).
func uploadMembers(m *Manifest) []FileRow {
	action := map[string]Action{}
	for _, a := range m.Actions {
		action[a.UnitID] = a.Action
	}
	var rows []FileRow
	for _, f := range m.Files {
		if action[f.UnitID] == ActionUpload {
			rows = append(rows, f)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Path < rows[j].Path })
	return rows
}

// PackUploadTar builds one tar.gz at destPath containing every upload-unit file
// under the manifest root, computing each member's sha256 and the whole
// archive's sha256 in a single pass. Symlinks are stored AS LINKS (never
// followed). The member index is included inside the tar as the first entry
// ("<basename>.members.tsv") so the archive is self-describing, and also
// returned so the caller can write it beside the tar and on iRODS.
//
// Entries are stored at their path relative to the manifest root (matching
// files.tsv), so the tar untars back into the folder layout.
func PackUploadTar(m *Manifest, destPath string) (*PackResult, error) {
	rows := uploadMembers(m)
	if len(rows) == 0 {
		return nil, fmt.Errorf("no upload-unit files to pack")
	}

	// First pass: hash every member and collect metadata, so the member index
	// can be written as the tar's first entry (self-describing archive).
	members := make([]Member, 0, len(rows))
	for _, f := range rows {
		abs := filepath.Join(m.Root, filepath.FromSlash(f.Path))
		fi, err := os.Lstat(abs)
		if err != nil {
			return nil, fmt.Errorf("lstat %s: %w", f.Path, err)
		}
		mem := Member{UnitID: f.UnitID, Path: f.Path, Size: fi.Size()}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(abs)
			if err != nil {
				return nil, fmt.Errorf("readlink %s: %w", f.Path, err)
			}
			mem.Link = target
			// no sha for a symlink (lstat-only); size is the link's own size
		} else {
			sha, err := fileSha256(abs)
			if err != nil {
				return nil, fmt.Errorf("sha256 %s: %w", f.Path, err)
			}
			mem.Sha256 = sha
		}
		members = append(members, mem)
	}

	indexBytes := []byte(renderMemberIndex(members))

	out, err := os.Create(destPath)
	if err != nil {
		return nil, err
	}
	defer out.Close()

	// Tee everything written to the file through a sha256 hasher so the whole
	// archive's sha is available without a second read.
	hasher := sha256.New()
	mw := io.MultiWriter(out, hasher)
	gz := gzip.NewWriter(mw)
	tw := tar.NewWriter(gz)

	indexName := filepath.Base(destPath) + ".members.tsv"

	// Write the member index as the first entry.
	if err := writeTarBytes(tw, indexName, indexBytes); err != nil {
		return nil, err
	}

	// Write every member.
	for _, mem := range members {
		abs := filepath.Join(m.Root, filepath.FromSlash(mem.Path))
		if mem.Link != "" {
			hdr := &tar.Header{
				Name:     mem.Path,
				Typeflag: tar.TypeSymlink,
				Linkname: mem.Link,
				Mode:     0o777,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, fmt.Errorf("tar header %s: %w", mem.Path, err)
			}
			continue
		}
		if err := writeTarFile(tw, abs, mem.Path, mem.Size); err != nil {
			return nil, err
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	if err := out.Sync(); err != nil {
		return nil, err
	}

	st, err := out.Stat()
	if err != nil {
		return nil, err
	}
	return &PackResult{
		TarPath:   destPath,
		TarSize:   st.Size(),
		TarSha256: hex.EncodeToString(hasher.Sum(nil)),
		Members:   members,
	}, nil
}

// renderMemberIndex renders the member index TSV: unit_id, path, size, sha256,
// link. Stable (members are already sorted by path).
func renderMemberIndex(members []Member) string {
	var b strings.Builder
	b.WriteString("unit_id\tpath\tsize\tsha256\tlink\n")
	for _, mem := range members {
		fmt.Fprintf(&b, "%s\t%s\t%d\t%s\t%s\n", mem.UnitID, mem.Path, mem.Size, mem.Sha256, mem.Link)
	}
	return b.String()
}

func writeTarBytes(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("tar header %s: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("tar write %s: %w", name, err)
	}
	return nil
}

// writeTarFile streams a regular file into the tar. size is the lstat size the
// member index recorded; if the file grew/shrank underfoot the tar writer will
// error on the byte-count mismatch, which is the safe outcome.
func writeTarFile(tw *tar.Writer, abs, name string, size int64) error {
	f, err := os.Open(abs)
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer f.Close()
	hdr := &tar.Header{Name: name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("tar header %s: %w", name, err)
	}
	n, err := io.Copy(tw, f)
	if err != nil {
		return fmt.Errorf("tar write %s: %w", name, err)
	}
	if n != size {
		return fmt.Errorf("%s: size changed while packing (wrote %d, expected %d)", name, n, size)
	}
	return nil
}
