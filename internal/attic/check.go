package attic

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// CheckOptions tunes verification strictness.
type CheckOptions struct {
	// ForRemove adds the stricter gates that must hold before mus may DELETE
	// local data: manifest.checksums must be true, and the sha256 column must be
	// populated for every non-symlink file. Without this, Check verifies only
	// what a dry-run upload needs.
	ForRemove bool

	// SkipDiskScan skips reconciling the manifest against the folder on disk
	// (used when the folder is not reachable from where check runs, e.g. unit
	// tests on a different machine than the data). Disk reconciliation is the
	// real safety check and should be ON for any live run.
	SkipDiskScan bool
}

// CheckReport is the outcome of Check: a list of problems (empty == pass) plus
// some counts for the human-readable summary.
type CheckReport struct {
	Problems []string
	// Unit counts (kept for callers/tests; not shown in the summary).
	UploadUnits int
	RmUnits     int
	DeleteUnits int
	// Per-action FILE counts + bytes, the file-level totals the summary shows.
	UploadFiles int
	UploadBytes int64
	RmFiles     int
	RmBytes     int64
	DeleteFiles int
	DeleteBytes int64
	// TotalFiles / TotalBytes across all actions.
	TotalFiles int
	TotalBytes int64
}

// OK reports whether the manifest passed (no problems).
func (r *CheckReport) OK() bool { return len(r.Problems) == 0 }

// Check verifies a loaded manifest: it is final and self-consistent, its bundle
// files match their recorded shas, and (unless SkipDiskScan) every file under
// root is accounted for in exactly one unit and unchanged since harvest. It
// never modifies anything. Problems are collected rather than returned on the
// first failure, so the operator sees the whole picture.
func Check(m *Manifest, opts CheckOptions) (*CheckReport, error) {
	r := &CheckReport{}

	// --- manifest-level gates -------------------------------------------------
	if m.FormatVersion != SupportedFormatVersion {
		r.add("manifest_format_version %d is not supported (want %d)", m.FormatVersion, SupportedFormatVersion)
	}
	if m.Draft {
		r.add("manifest is a draft (draft=true) — refuse; wait for the final bundle")
	}
	if !m.Final {
		r.add("manifest is not final (final=false) — refuse; wait for the final bundle")
	}
	if len(m.Reviewers) == 0 {
		r.add("manifest has no reviewers")
	}
	for _, rev := range m.Reviewers {
		if rev.Ready.IsReady != 1 {
			r.add("reviewer %s (%s) is not ready (is_ready=%d)", rev.Name, rev.ORCID, rev.Ready.IsReady)
		}
	}

	// --- bundle integrity: every file in the bundle matches files_sha256 ------
	// Skipped when the manifest was not loaded from a bundle dir (in-memory,
	// e.g. constructed in tests): there is nothing on disk to hash.
	if m.Dir != "" && len(m.FilesSha256) == 0 {
		r.add("manifest has no files_sha256 — cannot verify bundle integrity")
	}
	for rel, want := range m.FilesSha256 {
		if m.Dir == "" {
			break
		}
		got, err := fileSha256(filepath.Join(m.Dir, filepath.FromSlash(rel)))
		if err != nil {
			r.add("bundle file %s: %v", rel, err)
			continue
		}
		if !strings.EqualFold(got, want) {
			r.add("bundle file %s: sha256 mismatch (bundle tampered or truncated)", rel)
		}
	}

	// --- per-unit tallies + ELN completeness for upload units -----------------
	byUnit := map[string]*ActionRow{}
	for i := range m.Actions {
		a := &m.Actions[i]
		byUnit[a.UnitID] = a
		switch a.Action {
		case ActionUpload:
			r.UploadUnits++
			if strings.TrimSpace(a.DataProject) == "" {
				r.add("upload unit %s (%s): empty data_project", a.UnitID, a.Path)
			}
			if strings.TrimSpace(a.ELNExperimentID) == "" {
				r.add("upload unit %s (%s): empty eln_experiment_id", a.UnitID, a.Path)
			}
		case ActionRm:
			r.RmUnits++
		case ActionDelete:
			r.DeleteUnits++
		case ActionSkip:
			r.add("unit %s (%s) is skip/undecided — a manifest with any skip unit is refused", a.UnitID, a.Path)
		default:
			r.add("unit %s has unknown action %q", a.UnitID, a.Action)
		}
	}

	// --- checksums gate for removal ------------------------------------------
	if opts.ForRemove && !m.Checksums {
		r.add("--remove refused: manifest.checksums=false (no full per-file hash; re-export the bundle with checksums)")
	}

	// Per-action file/byte tallies from files.tsv joined to each unit's action.
	r.tallyFiles(m, byUnit)

	// --- disk reconciliation --------------------------------------------------
	if !opts.SkipDiskScan {
		r.reconcileDisk(m, byUnit, opts)
	}

	return r, nil
}

// tallyFiles counts files and bytes per action, by joining each files.tsv row to
// its unit's action. These file-level totals (not the unit counts) are what the
// summary reports — a single "back up" unit can be a directory of thousands of
// files, so unit counts mislead.
func (r *CheckReport) tallyFiles(m *Manifest, byUnit map[string]*ActionRow) {
	for i := range m.Files {
		f := &m.Files[i]
		r.TotalFiles++
		r.TotalBytes += f.Size
		unit := byUnit[f.UnitID]
		if unit == nil {
			continue
		}
		switch unit.Action {
		case ActionUpload:
			r.UploadFiles++
			r.UploadBytes += f.Size
		case ActionRm:
			r.RmFiles++
			r.RmBytes += f.Size
		case ActionDelete:
			r.DeleteFiles++
			r.DeleteBytes += f.Size
		}
	}
}

// reconcileDisk checks the folder on disk against files.tsv: every manifested
// file exists and is unchanged (lstat size/mtime/inode, plus sha256 when
// required), and no un-manifested file lurks under root. Symlinks are checked by
// their own lstat and never followed.
func (r *CheckReport) reconcileDisk(m *Manifest, byUnit map[string]*ActionRow, opts CheckOptions) {
	root := m.Root
	// Index the manifest's files by relative path.
	want := make(map[string]*FileRow, len(m.Files))
	for i := range m.Files {
		f := &m.Files[i]
		want[filepath.Clean(f.Path)] = f
	}

	// Walk the real folder and match against the manifest.
	seen := map[string]bool{}
	walkErr := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			r.add("walk %s: %v", p, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			r.add("relpath %s: %v", p, relErr)
			return nil
		}
		rel = filepath.Clean(rel)
		fr, ok := want[rel]
		if ok {
			// A manifested file is always reconciled normally, even if its name
			// also matches a signpost (README.md / mus.cfg are real upload units
			// in some harvests — backed up into the tar AND kept on disk).
			seen[rel] = true
			r.checkOneFile(p, rel, fr, m, opts)
			return nil
		}
		// Not in the manifest: tolerate only mus's own post-apply artifacts
		// (sidecar, member index, apply-log, .attic/). Anything else is a new,
		// unreviewed file and must be refused.
		if isSignpostOrManifestArtifact(rel) {
			return nil
		}
		r.add("file on disk not in manifest: %s (new/unreviewed file — refuse)", rel)
		return nil
	})
	if walkErr != nil {
		r.add("walking %s: %v", root, walkErr)
	}

	// Any manifested file we never saw on disk is missing.
	for rel := range want {
		if !seen[rel] {
			r.add("manifested file missing on disk: %s", rel)
		}
	}
}

// checkOneFile verifies one on-disk file against its FileRow. Uses Lstat so a
// symlink is checked as the link itself, never followed.
func (r *CheckReport) checkOneFile(abs, rel string, fr *FileRow, m *Manifest, opts CheckOptions) {
	fi, err := os.Lstat(abs)
	if err != nil {
		r.add("lstat %s: %v", rel, err)
		return
	}
	isSymlink := fi.Mode()&os.ModeSymlink != 0

	if !isSymlink && fi.Size() != fr.Size {
		r.add("%s: size changed (disk %d, manifest %d)", rel, fi.Size(), fr.Size)
	}
	if fi.ModTime().Unix() != fr.Mtime {
		r.add("%s: mtime changed (disk %d, manifest %d)", rel, fi.ModTime().Unix(), fr.Mtime)
	}
	if ino, ok := inodeOf(fi); ok && ino != fr.Inode {
		r.add("%s: inode changed (disk %d, manifest %d)", rel, ino, fr.Inode)
	}

	// sha256: required for removal on every non-symlink file. The symlink
	// legitimately has an empty manifest sha (lstat-only).
	if isSymlink {
		return
	}
	if opts.ForRemove {
		if fr.Sha256 == "" {
			r.add("%s: no sha256 in manifest (required for --remove)", rel)
			return
		}
		got, err := fileSha256(abs)
		if err != nil {
			r.add("%s: sha256: %v", rel, err)
			return
		}
		if !strings.EqualFold(got, fr.Sha256) {
			r.add("%s: sha256 changed since harvest (disk %s, manifest %s)", rel, got[:12], fr.Sha256[:12])
		}
	}
}

// isSignpostOrManifestArtifact reports whether a root-relative path is one of the
// files mus itself leaves behind (or the applied manifest dir). Checked ONLY for
// files that are NOT in the manifest — it excuses mus's own post-apply artifacts
// from the "new/unreviewed file" refusal. A file that IS a manifest unit is
// reconciled normally regardless of its name, so README.md / mus.cfg declared as
// upload units are checked for presence like any other data file.
func isSignpostOrManifestArtifact(rel string) bool {
	base := filepath.Base(rel)
	switch {
	case base == "mus.cfg" || base == "README.md" || base == "README.attic.md":
		return true
	case base == "apply-log.tsv":
		return true
	case strings.HasSuffix(base, ".mus"): // tar sidecar
		return true
	case strings.HasSuffix(base, ".members.tsv"): // member index signpost
		return true
	case strings.HasPrefix(rel, ".attic"+string(filepath.Separator)) || rel == ".attic":
		return true
	}
	return false
}

func fileSha256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (r *CheckReport) add(format string, args ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
}

// Summary renders a human-readable pass/fail block.
func (r *CheckReport) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d files, %s\n", ActionUpload.Label(), r.UploadFiles, humanBytes(r.UploadBytes))
	fmt.Fprintf(&b, "%s: %d files, %s\n", ActionRm.Label(), r.RmFiles, humanBytes(r.RmBytes))
	fmt.Fprintf(&b, "%s: %d files, %s\n", ActionDelete.Label(), r.DeleteFiles, humanBytes(r.DeleteBytes))
	if r.OK() {
		b.WriteString("check: PASS\n")
		return b.String()
	}
	probs := append([]string(nil), r.Problems...)
	sort.Strings(probs)
	fmt.Fprintf(&b, "check: FAIL (%d problem(s))\n", len(probs))
	for _, p := range probs {
		fmt.Fprintf(&b, "  - %s\n", p)
	}
	return b.String()
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
