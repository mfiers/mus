package attic

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RemovalBackend is the narrow slice of iron the removal engine needs: it only
// READS the server (existence + checksum + download) — removal never writes to
// iRODS. The real *iron.Client satisfies it via the removalBackend adapter in
// the CLI. A fake stands in for unit tests on a machine with no iron.
type RemovalBackend interface {
	// Exists reports whether a remote object exists.
	Exists(ctx context.Context, remote string) (bool, error)
	// Checksum returns the server-side sha256 (plain lowercase hex) for a remote
	// object.
	Checksum(ctx context.Context, remote string) (string, error)
	// Download fetches a remote object to a local path (a temp file OUTSIDE the
	// manifest root). Used by leg (c) to stream the tar back and re-verify its
	// contents before any local deletion.
	Download(ctx context.Context, remote, local string) error
}

// RemovalClass is one of the three deletion groups, kept separate because their
// remote-verification contracts differ.
type RemovalClass string

const (
	// ClassUpload: files backed up into THIS manifest's single tar. Removal is
	// gated on that tar existing on ManGO with a checksum matching the local
	// tar's sha256 (recorded at upload time in the sidecar / UploadResult).
	ClassUpload RemovalClass = "upload"
	// ClassRm: files already on ManGO under their own remote object (a pointer,
	// not in our tar). Removal is gated on THAT object existing — we cannot
	// re-derive its expected checksum from the manifest (the manifest's sha is of
	// the local file, and the pre-existing remote may be packed/owned
	// differently), so an rm unit requires an explicit per-file remote path to
	// verify. Until the manifest carries that path, rm removal is refused.
	ClassRm RemovalClass = "rm"
	// ClassDelete: junk. Never backed up, so there is nothing remote to verify —
	// gated only on the local file being unchanged since harvest.
	ClassDelete RemovalClass = "delete"
)

// Label returns the human-facing phrase for a removal class, matching
// Action.Label (the two types share the attic wire strings). Used in all
// user-visible removal output so the words are consistent with the plan/check.
func (c RemovalClass) Label() string {
	return Action(c).Label()
}

// RemovalItem is one local file considered for removal, with the facts needed to
// gate it.
type RemovalItem struct {
	Rel       string // root-relative path (forward or OS slashes; cleaned)
	Abs       string // absolute on-disk path
	Size      int64  // manifest-recorded size
	Mtime     int64  // manifest-recorded mtime (unix)
	Inode     uint64 // manifest-recorded inode
	Sha256    string // manifest-recorded sha256 (empty only for symlinks)
	IsSymlink bool   // detected at verify time (lstat)
}

// RemovalGroup is all the items of one class plus the single remote fact that
// gates the whole group (for ClassUpload: the tar). All-or-nothing: if any item
// fails local verification, the whole group is withheld.
type RemovalGroup struct {
	Class       RemovalClass
	Items       []RemovalItem
	RemoteTar   string            // ClassUpload only: the tar object that must verify
	ExpectedSha string            // ClassUpload only: whole-tar sha256 to match remote
	Members     map[string]string // ClassUpload only: in-tar member path → expected sha256 (leg (c))
	TotalBytes  int64
}

// RemovalResult is what a removal run produced, per group.
type RemovalResult struct {
	Group     RemovalClass
	Verified  bool     // the group's remote + local checks all passed
	Confirmed bool     // the operator (or --force) approved this group
	Removed   []string // rels actually os.Remove'd
	Skipped   []string // rels not removed (verification failed or declined)
	Problems  []string // why a group was withheld, or per-file remove errors
}

// RemovalOptions configures VerifyThenRemove.
type RemovalOptions struct {
	// Confirm is called once per verified group with a human summary; returning
	// true removes the group's local files, false withholds them. For --force the
	// caller passes a Confirm that always returns true. A nil Confirm is treated
	// as "decline everything" (safe default).
	Confirm func(group RemovalClass, items []RemovalItem, totalBytes int64, remoteNote string) bool
	// ELNConfirmed must be true for the ClassUpload group to be removable: the
	// design requires the ELN backup section + sample to exist before deletion (a
	// backup not recorded in the ELN is not the deliverable). The CLI sets this
	// from the backup pass's ELN report result.
	ELNConfirmed bool
	// WorkDir is where leg (c) downloads the tar for stream-back verification. It
	// MUST be outside the manifest root (the design forbids extracting inside
	// root). Empty → os.MkdirTemp default.
	WorkDir string
	// SkipTarStreamback disables leg (c) (stream-back + per-member hash). It exists
	// ONLY for unit tests that cannot provide a real tar via the fake backend; a
	// live run must never set it. When false (default), leg (c) runs.
	SkipTarStreamback bool
	// Now overrides time.Now for the apply-log timestamp (tests).
	Now func() time.Time
}

// BuildRemovalGroups partitions the manifest's files into the three removal
// classes, attaching the gating facts. The upload group is gated on the single
// tar recorded in UploadResult (its sha256 is the local tar's, verified against
// the remote at upload time and re-verified here before deletion). rm and delete
// groups carry no tar. Symlinks keep an empty expected sha (checked by lstat).
func BuildRemovalGroups(m *Manifest, up *UploadResult) ([]RemovalGroup, error) {
	if m.Root == "" {
		return nil, fmt.Errorf("manifest has no root — cannot locate files for removal")
	}
	action := map[string]Action{}
	for _, a := range m.Actions {
		action[a.UnitID] = a.Action
	}

	upload := RemovalGroup{Class: ClassUpload, Members: map[string]string{}}
	rm := RemovalGroup{Class: ClassRm}
	del := RemovalGroup{Class: ClassDelete}

	for _, f := range m.Files {
		rel := filepath.Clean(f.Path)
		item := RemovalItem{
			Rel:    rel,
			Abs:    filepath.Join(m.Root, filepath.FromSlash(f.Path)),
			Size:   f.Size,
			Mtime:  f.Mtime,
			Inode:  f.Inode,
			Sha256: f.Sha256,
		}
		switch action[f.UnitID] {
		case ActionUpload:
			upload.Items = append(upload.Items, item)
			upload.TotalBytes += f.Size
			// Expected in-tar member sha, keyed by the SAME forward-slash path the
			// tar stores (matching files.tsv / the member index). Symlinks have an
			// empty sha and are stored as links; they are not content-hashed.
			if f.Sha256 != "" {
				upload.Members[filepath.ToSlash(f.Path)] = strings.ToLower(f.Sha256)
			}
		case ActionRm:
			rm.Items = append(rm.Items, item)
			rm.TotalBytes += f.Size
		case ActionDelete:
			del.Items = append(del.Items, item)
			del.TotalBytes += f.Size
		}
	}

	if len(upload.Items) > 0 {
		if up == nil {
			return nil, fmt.Errorf("no upload result — cannot verify the backup tar before removing %d uploaded file(s)", len(upload.Items))
		}
		upload.RemoteTar = up.RemoteTar
		upload.ExpectedSha = up.TarSha256
	}

	var groups []RemovalGroup
	for _, g := range []RemovalGroup{upload, rm, del} {
		if len(g.Items) > 0 {
			groups = append(groups, g)
		}
	}
	return groups, nil
}

// VerifyThenRemove is the gated deletion engine implementing the design's triple
// check. For each group it:
//
//	leg (a) local unchanged — every local file: lstat size/mtime/inode == manifest
//	        and a full sha256 re-hash == manifest (symlink: lstat only, no sha).
//	leg (b) remote intact — ClassUpload: the backup tar exists on ManGO and its
//	        server checksum == the tar sha recorded at upload.
//	leg (c) tar content — ClassUpload: ONE streamed download of the tar (to a temp
//	        dir OUTSIDE root), hashing the whole gz stream (== recorded sha) AND
//	        every member while untarring (each == the manifest's per-file sha), with
//	        no member missing or unexpected. Plus: the ELN section+sample must be
//	        confirmed (opts.ELNConfirmed).
//
// ClassRm is refused (the manifest records no per-file remote object to verify).
// ClassDelete (junk) is never backed up, so legs (b)/(c) are N/A — leg (a) only.
//
// It is all-or-nothing PER GROUP: a single failed check withholds the whole group
// (nothing in it is deleted). It never follows a symlink (lstat only) and never
// touches the manifest bundle dir. Removal reads the server but never writes it.
func VerifyThenRemove(ctx context.Context, groups []RemovalGroup, backend RemovalBackend, opts RemovalOptions) ([]RemovalResult, error) {
	results := make([]RemovalResult, 0, len(groups))
	for _, g := range groups {
		res := RemovalResult{Group: g.Class}

		// --- remote gate ------------------------------------------------------
		remoteNote := ""
		remoteOK := true
		switch g.Class {
		case ClassUpload:
			// The ELN record must exist before we delete the only local copy — a
			// backup that isn't recorded is not the deliverable (design leg (c) tail).
			if !opts.ELNConfirmed {
				res.Problems = append(res.Problems, "ELN backup section/sample not confirmed — refuse removal (re-run apply so the report posts first)")
				remoteOK = false
			}
			// Leg (b): the tar object exists and its server checksum matches.
			ok, note, err := verifyRemoteTar(ctx, backend, g.RemoteTar, g.ExpectedSha)
			remoteNote = note
			if err != nil {
				res.Problems = append(res.Problems, fmt.Sprintf("remote tar check (leg b): %v", err))
				remoteOK = false
			} else if !ok {
				res.Problems = append(res.Problems, note)
				remoteOK = false
			}
			// Leg (c): stream the tar back once and re-verify the whole-stream sha
			// AND every member vs the manifest. This proves the uploaded tar holds
			// the correct bytes for every file — not just that the object equals
			// what we uploaded. Skipped only in unit tests with no real tar.
			if remoteOK && !opts.SkipTarStreamback {
				cok, cnote, cerr := verifyTarContent(ctx, backend, g, opts.WorkDir)
				if cerr != nil {
					res.Problems = append(res.Problems, fmt.Sprintf("tar stream-back (leg c): %v", cerr))
					remoteOK = false
				} else if !cok {
					res.Problems = append(res.Problems, cnote)
					remoteOK = false
				} else {
					remoteNote = remoteNote + "; " + cnote
				}
			}
		case ClassRm:
			// A manifest rm unit means "already on ManGO" but does not (yet)
			// record WHERE, so we cannot prove the backup before deleting. Refuse
			// rather than trust an unverified claim — this is the mus rm invariant.
			res.Problems = append(res.Problems, "rm-unit removal refused: the manifest does not record the pre-existing remote object to verify against")
			remoteOK = false
			remoteNote = "rm units: not verifiable (refused)"
		case ClassDelete:
			remoteNote = "junk (no backup to verify)"
		}

		// --- local gate (always run, so problems are reported together) -------
		localOK := true
		for i := range g.Items {
			if err := verifyLocalUnchanged(&g.Items[i]); err != nil {
				res.Problems = append(res.Problems, err.Error())
				localOK = false
			}
		}

		res.Verified = remoteOK && localOK
		if !res.Verified {
			for _, it := range g.Items {
				res.Skipped = append(res.Skipped, it.Rel)
			}
			results = append(results, res)
			continue
		}

		// --- confirm + delete -------------------------------------------------
		approve := false
		if opts.Confirm != nil {
			approve = opts.Confirm(g.Class, g.Items, g.TotalBytes, remoteNote)
		}
		res.Confirmed = approve
		if !approve {
			for _, it := range g.Items {
				res.Skipped = append(res.Skipped, it.Rel)
			}
			results = append(results, res)
			continue
		}
		for _, it := range g.Items {
			if err := os.Remove(it.Abs); err != nil {
				res.Problems = append(res.Problems, fmt.Sprintf("remove %s: %v", it.Rel, err))
				res.Skipped = append(res.Skipped, it.Rel)
				continue
			}
			res.Removed = append(res.Removed, it.Rel)
		}
		results = append(results, res)
	}
	return results, nil
}

// verifyRemoteTar confirms the backup tar still exists on ManGO and its server
// checksum matches the local tar's sha256 recorded at upload. It reuses the same
// strict hex comparison as the upload verify.
func verifyRemoteTar(ctx context.Context, backend RemovalBackend, remote, expectedSha string) (bool, string, error) {
	if remote == "" || expectedSha == "" {
		return false, "backup tar not recorded — cannot verify before removal", nil
	}
	exists, err := backend.Exists(ctx, remote)
	if err != nil {
		return false, "", fmt.Errorf("exists %s: %w", remote, err)
	}
	if !exists {
		return false, fmt.Sprintf("backup tar missing on ManGO: %s", remote), nil
	}
	got, err := backend.Checksum(ctx, remote)
	if err != nil {
		return false, "", fmt.Errorf("checksum %s: %w", remote, err)
	}
	if !checksumsMatch(expectedSha, got) {
		return false, fmt.Sprintf("backup tar checksum mismatch on %s (local %s, remote %s) — NOT removing",
			remote, shortSha(expectedSha), shortSha(got)), nil
	}
	return true, fmt.Sprintf("tar verified on ManGO (%s)", remote), nil
}

// verifyTarContent is leg (c): download the backup tar ONCE to a temp dir outside
// the manifest root, then in a single streaming pass verify (1) the whole gzip
// stream's sha256 equals the recorded tar sha, and (2) every regular member's
// sha256 equals the manifest's recorded sha for that path, and that every
// expected member is present. It never extracts to disk — members are hashed from
// the stream. This proves the uploaded tar holds the correct bytes for every
// file, which an object-level checksum (leg b) alone cannot.
func verifyTarContent(ctx context.Context, backend RemovalBackend, g RemovalGroup, workDir string) (bool, string, error) {
	if g.RemoteTar == "" || g.ExpectedSha == "" {
		return false, "backup tar not recorded — cannot stream-back", nil
	}
	dir := workDir
	if dir == "" {
		d, err := os.MkdirTemp("", "mus-attic-remove-")
		if err != nil {
			return false, "", fmt.Errorf("temp dir: %w", err)
		}
		dir = d
		defer os.RemoveAll(dir)
	}
	local := filepath.Join(dir, "streamback-"+filepath.Base(g.RemoteTar))
	defer os.Remove(local)

	if err := backend.Download(ctx, g.RemoteTar, local); err != nil {
		return false, "", fmt.Errorf("download %s: %w", g.RemoteTar, err)
	}

	f, err := os.Open(local)
	if err != nil {
		return false, "", fmt.Errorf("open streamed tar: %w", err)
	}
	defer f.Close()

	// Tee the raw (gzip) bytes through a sha256 so the whole-stream digest is
	// computed in the same pass that untars + hashes members.
	wholeHash := sha256.New()
	tee := io.TeeReader(f, wholeHash)

	gz, err := gzip.NewReader(tee)
	if err != nil {
		return false, "", fmt.Errorf("gunzip streamed tar: %w", err)
	}
	defer gz.Close()

	seen := map[string]bool{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, "", fmt.Errorf("read tar entry: %w", err)
		}
		name := filepath.ToSlash(filepath.Clean(hdr.Name))
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			memHash := sha256.New()
			if _, err := io.Copy(memHash, tr); err != nil {
				return false, "", fmt.Errorf("hash member %s: %w", name, err)
			}
			want, ok := g.Members[name]
			if !ok {
				// Non-data entries (the self-describing member index) are expected
				// and carry no manifest sha; ignore them. Anything else that is NOT
				// in the manifest is a surprise member — refuse.
				if isTarMetaEntry(name) {
					continue
				}
				return false, fmt.Sprintf("tar holds an unexpected member not in the manifest: %s — NOT removing", name), nil
			}
			got := hex.EncodeToString(memHash.Sum(nil))
			if !strings.EqualFold(got, want) {
				return false, fmt.Sprintf("tar member %s sha mismatch (tar %s, manifest %s) — NOT removing",
					name, shortSha(got), shortSha(want)), nil
			}
			seen[name] = true
		case tar.TypeSymlink, tar.TypeLink:
			// Symlinks are stored as links and have no content sha (leg a / lstat
			// covers them); nothing to hash.
			seen[name] = true
		default:
			// directories etc. — nothing to verify.
		}
	}

	// Every expected content member must have appeared in the tar.
	var missing []string
	for name := range g.Members {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return false, fmt.Sprintf("tar is missing %d expected member(s), e.g. %s — NOT removing", len(missing), missing[0]), nil
	}

	// Finally, the whole-stream digest must equal the recorded tar sha.
	whole := hex.EncodeToString(wholeHash.Sum(nil))
	if !checksumsMatch(g.ExpectedSha, whole) {
		return false, fmt.Sprintf("streamed tar whole-sha mismatch (stream %s, recorded %s) — NOT removing",
			shortSha(whole), shortSha(g.ExpectedSha)), nil
	}
	return true, fmt.Sprintf("tar streamed back + %d members verified", len(seen)), nil
}

// isTarMetaEntry reports whether an in-tar path is a mus-written metadata entry
// (the self-describing member index) rather than a data member.
func isTarMetaEntry(name string) bool {
	base := filepath.Base(name)
	return strings.HasSuffix(base, ".members.tsv")
}

// verifyLocalUnchanged re-checks one file against its manifest row: lstat
// size/mtime/inode, then a full sha256 re-hash for non-symlinks. A symlink is
// checked as the link itself (never followed) and has no sha. Any drift is an
// error — a changed file means the manifest no longer describes what is on disk,
// so it must NOT be deleted.
func verifyLocalUnchanged(it *RemovalItem) error {
	fi, err := os.Lstat(it.Abs)
	if err != nil {
		return fmt.Errorf("%s: lstat: %v", it.Rel, err)
	}
	it.IsSymlink = fi.Mode()&os.ModeSymlink != 0
	if it.IsSymlink {
		if fi.ModTime().Unix() != it.Mtime {
			return fmt.Errorf("%s: symlink mtime changed since harvest — refuse", it.Rel)
		}
		if ino, ok := inodeOf(fi); ok && ino != it.Inode {
			return fmt.Errorf("%s: symlink inode changed since harvest — refuse", it.Rel)
		}
		return nil
	}
	if fi.Size() != it.Size {
		return fmt.Errorf("%s: size changed (disk %d, manifest %d) — refuse", it.Rel, fi.Size(), it.Size)
	}
	if fi.ModTime().Unix() != it.Mtime {
		return fmt.Errorf("%s: mtime changed (disk %d, manifest %d) — refuse", it.Rel, fi.ModTime().Unix(), it.Mtime)
	}
	if ino, ok := inodeOf(fi); ok && ino != it.Inode {
		return fmt.Errorf("%s: inode changed (disk %d, manifest %d) — refuse", it.Rel, ino, it.Inode)
	}
	if it.Sha256 == "" {
		return fmt.Errorf("%s: no sha256 in manifest — refuse (re-export the bundle with checksums)", it.Rel)
	}
	got, err := fileSha256(it.Abs)
	if err != nil {
		return fmt.Errorf("%s: sha256: %v", it.Rel, err)
	}
	if !strings.EqualFold(got, it.Sha256) {
		return fmt.Errorf("%s: sha256 changed since harvest (disk %s, manifest %s) — refuse", it.Rel, shortSha(got), shortSha(it.Sha256))
	}
	return nil
}

// WriteApplyLog records what the removal run did, one row per file, in the
// manifest root as apply-log.tsv. It appends if the file exists so repeated
// removal runs accumulate an audit trail. Columns are pinned.
func WriteApplyLog(root string, results []RemovalResult, now func() time.Time) (string, error) {
	if now == nil {
		now = time.Now
	}
	path := filepath.Join(root, "apply-log.tsv")
	existed := false
	if _, err := os.Stat(path); err == nil {
		existed = true
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", fmt.Errorf("open apply-log: %w", err)
	}
	defer f.Close()

	if !existed {
		if _, err := fmt.Fprintln(f, "timestamp\tgroup\toutcome\tpath"); err != nil {
			return "", err
		}
	}
	ts := now().UTC().Format(time.RFC3339)

	// Stable output: sort rels within each outcome.
	write := func(group RemovalClass, outcome string, rels []string) error {
		sorted := append([]string(nil), rels...)
		sort.Strings(sorted)
		for _, rel := range sorted {
			if _, err := fmt.Fprintf(f, "%s\t%s\t%s\t%s\n", ts, group, outcome, rel); err != nil {
				return err
			}
		}
		return nil
	}
	for _, res := range results {
		if err := write(res.Group, "removed", res.Removed); err != nil {
			return "", err
		}
		if err := write(res.Group, "kept", res.Skipped); err != nil {
			return "", err
		}
	}
	return path, nil
}

// PruneEmptyDirs removes directories under root that are now empty as a result of
// removal, walking each removed file's ancestor chain bottom-up and deleting a
// directory only when it holds nothing. It stops at root (never removes root
// itself) and removes a directory only when os.Remove succeeds (which fails on a
// non-empty dir), so a dir still holding a signpost or a kept file is left alone.
// Returns the directories it removed (root-relative), for the log.
func PruneEmptyDirs(root string, removedRels []string) []string {
	// Collect candidate dirs = every ancestor of every removed file, deepest first.
	candidates := map[string]bool{}
	for _, rel := range removedRels {
		dir := filepath.Dir(filepath.Clean(rel))
		for dir != "." && dir != string(filepath.Separator) && dir != "" {
			candidates[dir] = true
			dir = filepath.Dir(dir)
		}
	}
	// Deepest paths first so a child is removed before its parent is tried.
	ordered := make([]string, 0, len(candidates))
	for d := range candidates {
		ordered = append(ordered, d)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return strings.Count(ordered[i], string(filepath.Separator)) >
			strings.Count(ordered[j], string(filepath.Separator))
	})

	var pruned []string
	for _, rel := range ordered {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		// os.Remove on a directory succeeds only if it is empty — exactly the gate
		// we want ("dirs removed only when empty"). Any error (not empty, gone,
		// permission) just leaves it.
		if err := os.Remove(abs); err == nil {
			pruned = append(pruned, rel)
		}
	}
	return pruned
}

// shortSha returns the first 12 hex chars of a checksum for compact messages,
// tolerating a short/empty input.
func shortSha(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 12 {
		return s
	}
	return s[:12]
}
