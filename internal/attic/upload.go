package attic

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// IRODSBackend is the narrow slice of iron.Client that the apply engine needs.
// Defining it here (rather than depending on *iron.Client directly) lets the
// orchestration be unit-tested on a machine with no iron/iRODS — a fake backend
// stands in. *iron.Client satisfies this interface via ironBackend in the CLI.
type IRODSBackend interface {
	// Mkdir creates the remote collection (and parents), no error if it exists.
	Mkdir(ctx context.Context, remote string) error
	// Exists reports whether a remote object/collection exists.
	Exists(ctx context.Context, remote string) (bool, error)
	// Upload sends a local file to a remote path, verifying the transfer.
	Upload(ctx context.Context, local, remote string) error
	// Checksum returns the server-side checksum for a remote object.
	Checksum(ctx context.Context, remote string) (string, error)
	// MetaSet sets (replaces) an AVU on a remote object.
	MetaSet(ctx context.Context, remote, key, value string) error
	// Chmod sets an ACL (own/read/write/null) for a user or group.
	Chmod(ctx context.Context, permission, userOrGroup, path string, recursive bool) error
}

// UploadResult records what a successful backup-upload produced, so the ELN
// step and a later --remove can rely on verified facts rather than re-deriving
// them.
type UploadResult struct {
	TarPath       string    // local tar.gz that was packed and uploaded
	TarSize       int64     // size of the local tar
	TarSha256     string    // sha256 of the local tar (whole-archive, from pack)
	RemoteTar     string    // iRODS path the tar landed at
	RemoteSha256  string    // server-reported checksum after upload (verified == TarSha256 shape permitting)
	MemberCount   int       // number of packed members (files + symlinks)
	MemberIndex   string    // local path of the member index TSV signpost
	SidecarPath   string    // local path of the <tar>.mus sidecar
	UploadedAt    time.Time // when the upload+verify completed
	GroupACLError string    // non-empty if the group-ACL stamp failed (non-fatal)
}

// UploadOptions configures the backup-upload half of apply (no removal).
type UploadOptions struct {
	// WorkDir is where the tar.gz is packed before upload. Defaults to the OS
	// temp dir. The tar is NOT written inside the manifest root.
	WorkDir string
	// Group is the iRODS user-group stamped with `own` on the uploaded tar.
	// Empty disables group-ACL stamping (matches mus's irods_group= opt-out).
	Group string
	// UploadedBy is the ELN/iron user recorded in the sidecar (best-effort).
	UploadedBy string
	// Now, if set, overrides time.Now (tests). nil → time.Now.
	Now func() time.Time
}

func (o UploadOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// RunUpload performs the backup half of apply: pack one tar.gz of every upload
// unit, upload it to the data_project's ManGO path, verify the remote checksum,
// stamp review AVUs + group ACL, and leave the local signposts (<tar>.mus
// sidecar + member index TSV). It does NOT remove anything and does NOT touch
// the ELN — those are separate steps. The manifest must already have passed
// Check.
//
// RunUpload is pure orchestration over the backend + a Plan; all iRODS calls go
// through the injected IRODSBackend so it is unit-testable without iron.
func RunUpload(ctx context.Context, m *Manifest, plan *Plan, backend IRODSBackend, opts UploadOptions) (*UploadResult, error) {
	if m.Root == "" {
		return nil, fmt.Errorf("manifest root is empty")
	}
	workDir := opts.WorkDir
	if workDir == "" {
		workDir = os.TempDir()
	}

	// 1. Pack the tar.gz (never inside the manifest root).
	tarPath := filepath.Join(workDir, plan.TarBasename)
	packed, err := PackUploadTar(m, tarPath)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", plan.TarBasename, err)
	}

	// 2. Ensure the remote collection exists, then upload the tar.
	if err := backend.Mkdir(ctx, plan.RemoteDir); err != nil {
		return nil, fmt.Errorf("mkdir remote %s: %w", plan.RemoteDir, err)
	}
	if err := backend.Upload(ctx, tarPath, plan.RemoteTar); err != nil {
		return nil, fmt.Errorf("upload %s → %s: %w", tarPath, plan.RemoteTar, err)
	}

	// 3. Verify the remote checksum against the local tar sha. Mango may report
	// the digest in a different encoding (hex vs sha2-base64); compare with a
	// tolerant matcher rather than raw equality.
	remoteSum, err := backend.Checksum(ctx, plan.RemoteTar)
	if err != nil {
		return nil, fmt.Errorf("checksum %s: %w", plan.RemoteTar, err)
	}
	if !checksumsMatch(packed.TarSha256, remoteSum) {
		return nil, fmt.Errorf("remote checksum mismatch for %s: local sha256 %s, remote reports %s",
			plan.RemoteTar, packed.TarSha256, remoteSum)
	}

	uploadedAt := opts.now()

	// 4. Stamp review AVUs on the tar object.
	avus := reviewAVUs(m, uploadedAt)
	for _, kv := range avus {
		if err := backend.MetaSet(ctx, plan.RemoteTar, kv.key, kv.value); err != nil {
			return nil, fmt.Errorf("set AVU %s on %s: %w", kv.key, plan.RemoteTar, err)
		}
	}

	// 5. Group ACL (non-fatal — the bytes are already up and verified).
	result := &UploadResult{
		TarPath:      tarPath,
		TarSize:      packed.TarSize,
		TarSha256:    packed.TarSha256,
		RemoteTar:    plan.RemoteTar,
		RemoteSha256: remoteSum,
		MemberCount:  len(packed.Members),
		UploadedAt:   uploadedAt,
	}
	if opts.Group != "" {
		if err := backend.Chmod(ctx, "own", opts.Group, plan.RemoteTar, false); err != nil {
			result.GroupACLError = err.Error()
		}
	}

	// 6. Write the local signposts: the member index TSV and the <tar>.mus
	// sidecar, both beside the manifest root so the folder remains self-
	// describing after removal.
	indexPath := filepath.Join(m.Root, plan.TarBasename+".members.tsv")
	if err := os.WriteFile(indexPath, []byte(renderMemberIndex(packed.Members)), 0o644); err != nil {
		return nil, fmt.Errorf("write member index %s: %w", indexPath, err)
	}
	result.MemberIndex = indexPath

	sidecarPath, err := writeTarSidecar(m, plan, packed, uploadedAt, opts.UploadedBy)
	if err != nil {
		return nil, fmt.Errorf("write sidecar: %w", err)
	}
	result.SidecarPath = sidecarPath

	return result, nil
}

type avuKV struct{ key, value string }

// reviewAVUs builds the review-provenance AVUs stamped on the uploaded tar:
// which review this came from, the archive id, the reviewers, and when it was
// reviewed+backed-up.
func reviewAVUs(m *Manifest, uploadedAt time.Time) []avuKV {
	var reviewers []string
	for _, r := range m.Reviewers {
		if name := strings.TrimSpace(r.Name); name != "" {
			reviewers = append(reviewers, name)
		}
	}
	return []avuKV{
		{"mus_attic_review", "true"},
		{"mus_attic_archive", m.Archive},
		{"mus_attic_reviewers", strings.Join(reviewers, ", ")},
		{"mus_attic_reviewed_at", uploadedAt.UTC().Format(time.RFC3339)},
	}
}

// checksumsMatch compares a local hex sha256 against iron's reported remote
// checksum. Confirmed against KU Leuven Mango (2026-11-29): `iron checksum`
// returns a plain lowercase hex sha256 equal to sha256(contents) — the exact
// value the packer computes. So the comparison is a straight case-insensitive
// hex equality. Any difference is a real integrity failure, not an encoding
// artefact.
func checksumsMatch(localHex, remote string) bool {
	localHex = strings.ToLower(strings.TrimSpace(localHex))
	remote = strings.ToLower(strings.TrimSpace(remote))
	return remote != "" && localHex == remote
}
