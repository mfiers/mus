// Package cli — `mus attic apply` and `mus attic fetch`.
package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"codeberg.org/mfiers/mus/internal/attic"
	"codeberg.org/mfiers/mus/internal/config"
	"codeberg.org/mfiers/mus/internal/defaults"
	"codeberg.org/mfiers/mus/internal/eln"
	"codeberg.org/mfiers/mus/internal/iron"
)

// fileSha256Hex returns the lowercase hex sha256 of a file's contents.
func fileSha256Hex(path string) (string, error) {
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

// ironBackend adapts *iron.Client to attic.IRODSBackend — the narrow slice of
// iron the apply engine needs. It pins the upload options apply always wants
// (checksum-verified, non-exclusive overwrite is fine for a fresh archive tar).
type ironBackend struct{ c *iron.Client }

func (b ironBackend) Mkdir(ctx context.Context, remote string) error {
	return b.c.Mkdir(ctx, remote)
}
func (b ironBackend) Exists(ctx context.Context, remote string) (bool, error) {
	return b.c.Exists(ctx, remote)
}
func (b ironBackend) Upload(ctx context.Context, local, remote string) error {
	return b.c.Upload(ctx, local, remote, iron.UploadOpts{VerifyChecksum: true})
}
func (b ironBackend) Checksum(ctx context.Context, remote string) (string, error) {
	return b.c.Checksum(ctx, remote)
}
func (b ironBackend) MetaSet(ctx context.Context, remote, key, value string) error {
	return b.c.MetaSet(ctx, remote, key, value)
}
func (b ironBackend) Chmod(ctx context.Context, permission, userOrGroup, path string, recursive bool) error {
	return b.c.Chmod(ctx, permission, userOrGroup, path, recursive)
}

// elnBackend adapts *eln.Client to attic.ELNBackend — the slice of ELN the
// attic report needs.
type elnBackend struct{ c *eln.Client }

func (b elnBackend) ListSections(expID int64) ([]eln.ExperimentSection, error) {
	return b.c.ListExperimentSections(expID, false)
}
func (b elnBackend) CreateComment(expID int64, title, htmlBody string) (int64, error) {
	return b.c.CreateCommentSection(expID, title, htmlBody)
}
func (b elnBackend) UpdateSection(journalID int64, htmlBody string) error {
	return b.c.UpdateSectionContent(journalID, htmlBody)
}
func (b elnBackend) FindSampleType(name string) (*eln.SampleType, error) {
	return b.c.FindSampleTypeByName(name)
}
func (b elnBackend) ListSampleTypeMetas(sampleTypeID int64) ([]eln.SampleTypeMeta, error) {
	return b.c.ListSampleTypeMetas(sampleTypeID)
}
func (b elnBackend) CreateSample(req eln.CreateSampleReq) (*eln.Sample, error) {
	return b.c.CreateSample(req)
}
func (b elnBackend) CreateSamplesSection(expID int64, header string) (int64, error) {
	return b.c.CreateExperimentSection(expID, "SAMPLESOUT", header)
}
func (b elnBackend) LinkSamples(journalID int64, sampleIDs []int64) error {
	return b.c.LinkSamplesToSection(journalID, sampleIDs)
}

func newAtticApplyCmd() *cobra.Command {
	var manifestDir string
	var remove bool
	var yes bool
	var skipDiskScan bool
	var dryRun bool
	var refresh bool
	cmd := &cobra.Command{
		Use:   "apply [DIR]",
		Short: "back the folder up to ManGO + ELN (dry-run by default; --remove to delete local after)",
		Long: "mus attic apply runs check first, then (dry-run by default) shows the\n" +
			"backup plan: one tar.gz for the folder, the ELN report, the signpost\n" +
			"files. Without --remove it uploads + reports but deletes nothing. With\n" +
			"--remove it additionally triple-checks every file and, after your OK,\n" +
			"removes the local copies.\n\n" +
			"With no --manifest-dir it uses the manifest cached in DIR/.attic,\n" +
			"fetching it from attic.fie.rs first if it is missing or out of date\n" +
			"(DIR defaults to the current directory).",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			folder := "."
			if len(args) == 1 {
				folder = args[0]
			}
			m, err := loadManifestForCLI(cmd, atticManifestSource{
				manifestDir: manifestDir, folder: folder, refresh: refresh,
			})
			if err != nil {
				return err
			}
			// Always verify before planning or acting.
			rep, err := attic.Check(m, attic.CheckOptions{
				ForRemove:    remove,
				SkipDiskScan: skipDiskScan,
			})
			if err != nil {
				return err
			}
			if !rep.OK() {
				fmt.Fprint(cmd.ErrOrStderr(), rep.Summary())
				return fmt.Errorf("manifest check failed — not applying")
			}
			plan, err := attic.BuildPlan(m, defaults.IRODSHome)
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), rep.Summary())
			fmt.Fprint(cmd.OutOrStdout(), plan.Summary(remove))
			if dryRun {
				return nil
			}

			// Real apply, backup half: pack + upload + verify + AVUs + signposts +
			// ELN report. Returns the verified facts the removal half needs.
			up, env, err := runAtticUpload(cmd, m, plan)
			if err != nil {
				return err
			}

			// Resolve the folder once for the site apply-log POSTs (best-effort).
			folderAbs, _ := realPathAbs(folder)

			// Backup-phase apply-log: tell the site what was uploaded. Best-effort;
			// the local record and ManGO are the truth, so a failure only warns.
			postApplyLog(cmd, folderAbs, m, attic.PhaseBackup, attic.BuildBackupApplyLog(m, up))

			if !remove {
				return nil
			}
			// Removal half: verify every local file is unchanged and the backup tar
			// is intact on ManGO, then (per-group, interactive unless --yes) delete
			// the local copies and re-render the ELN section as removed.
			return runAtticRemove(cmd, m, up, env, yes, folderAbs)
		},
	}
	cmd.Flags().StringVar(&manifestDir, "manifest-dir", "", "use this extracted manifest dir verbatim (skip the cache + auto-fetch)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", true, "show the plan without uploading, reporting or removing (default)")
	cmd.Flags().BoolVar(&remove, "remove", false, "after a verified backup, remove the local copies (triple-checked, interactive)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the interactive confirmation (still requires every check to pass)")
	cmd.Flags().BoolVar(&skipDiskScan, "skip-disk-scan", false, "skip reconciling against the folder on disk (NOT for live runs)")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "force re-fetch of the manifest even if a current cache exists")
	return cmd
}

// applyEnv carries the live backends + resolved config the removal half reuses
// after the backup half built them, so --remove does not re-open iron/ELN or
// re-resolve the cascade.
type applyEnv struct {
	iron         *iron.Client
	eln          *eln.Client
	sampleType   string
	elnConfirmed bool // the backup pass posted the ELN section + sample OK (gate for --remove)
}

// runAtticUpload executes the backup half of apply against the real iRODS via
// iron: pack one tar, upload it to the data_project's ManGO path, verify the
// checksum, stamp review AVUs + group ACL, leave the local signposts, and post
// the ELN backup report. It returns the verified UploadResult and the live
// backends so the removal half can verify + re-render without reconnecting. It
// removes nothing.
func runAtticUpload(cmd *cobra.Command, m *attic.Manifest, plan *attic.Plan) (*attic.UploadResult, *applyEnv, error) {
	out := cmd.OutOrStdout()

	ironClient, err := iron.New()
	if err != nil {
		return nil, nil, fmt.Errorf("iron unavailable (needed for upload): %w", err)
	}

	// Resolve the iRODS group ACL from the folder cascade, falling back to the
	// baked-in default. An explicit empty value opts out.
	group := defaults.IRODSGroup
	sampleType := "Data"
	if env, err := config.Load(m.Root); err == nil {
		if env.Has("irods_group") {
			group = env.String("irods_group")
		}
		if env.Has("eln_sample_type") {
			sampleType = env.String("eln_sample_type")
		}
	}

	// ELN client (for the sidecar uploader name and the backup report). The
	// report requires it; without it we refuse real apply, because a backup
	// that isn't recorded in the ELN is not the deliverable.
	elnClient, err := openELN()
	if err != nil {
		return nil, nil, fmt.Errorf("ELN unavailable (needed for the backup report): %w — run `mus eln login`", err)
	}
	env := &applyEnv{iron: ironClient, eln: elnClient, sampleType: sampleType}

	uploadedBy := ""
	if u, err := elnClient.CurrentUser(); err == nil {
		uploadedBy = u.FullName()
	}

	fmt.Fprintf(out, "\npacking + uploading %s → %s …\n", plan.TarBasename, plan.RemoteTar)
	res, err := attic.RunUpload(cmd.Context(), m, plan, ironBackend{c: ironClient}, attic.UploadOptions{
		Group:      group,
		UploadedBy: uploadedBy,
	})
	if err != nil {
		return nil, nil, err
	}

	fmt.Fprintf(out, "✓ uploaded %d members, %s\n", res.MemberCount, humanBytesCLI(res.TarSize))
	fmt.Fprintf(out, "  %-9s %s\n", "remote", res.RemoteTar)
	fmt.Fprintf(out, "  %-9s %s  (verified against remote)\n", "sha256", res.TarSha256)
	fmt.Fprintf(out, "  %-9s %s\n", "sidecar", res.SidecarPath)
	fmt.Fprintf(out, "  %-9s %s\n", "members", res.MemberIndex)
	if res.GroupACLError != "" {
		fmt.Fprintf(out, "  ⚠ group ACL (%s) not stamped: %s\n", group, res.GroupACLError)
	}

	// ELN backup report: one readable section + one sample for the tar.
	fmt.Fprintf(out, "\nposting ELN backup report to experiment %s …\n", m.ELN.ExperimentID)
	rep, err := attic.RunELNReport(m, res, elnBackend{c: elnClient}, attic.ELNReportOptions{SampleTypeName: sampleType})
	if err != nil {
		// The bytes are safely on ManGO and verified; a failed report must not
		// read as a failed backup. Report loudly. If the operator asked for
		// --remove, we must NOT proceed to delete when the record is incomplete —
		// so surface the error and let the caller abort removal.
		fmt.Fprintf(out, "  ⚠ ELN report failed: %v\n", err)
		fmt.Fprintf(out, "    (backup is safe on ManGO; re-run apply to retry the report — it is idempotent)\n")
		return res, env, nil
	}
	verb := "created"
	if rep.Updated {
		verb = "updated"
	}
	fmt.Fprintf(out, "✓ ELN section %s (journal %d)\n", verb, rep.SectionJournalID)
	if rep.SampleID != 0 {
		fmt.Fprintf(out, "  %-9s %d linked to section %d\n", "sample", rep.SampleID, rep.SampleSectionID)
	} else if rep.SampleWarning != "" {
		fmt.Fprintf(out, "  ⚠ sample not registered: %s\n", rep.SampleWarning)
	}

	// The removal gate (design leg (c) tail) requires BOTH the readable section
	// and the tar sample to exist. Only then may --remove delete the local copy.
	env.elnConfirmed = rep.SectionJournalID != 0 && rep.SampleID != 0

	return res, env, nil
}

// runAtticRemove is the gated deletion half of apply. It runs only after a
// verified backup (runAtticUpload) in the SAME invocation, so the UploadResult's
// tar sha is fresh and the backend handles are live. It verifies every local
// file is unchanged and the backup tar is intact on ManGO, confirms per group
// (interactive unless --yes), removes the local copies, writes apply-log.tsv, and
// re-renders the ELN section as removed.
func runAtticRemove(cmd *cobra.Command, m *attic.Manifest, up *attic.UploadResult, env *applyEnv, assumeYes bool, folderAbs string) error {
	out := cmd.OutOrStdout()

	groups, err := attic.BuildRemovalGroups(m, up)
	if err != nil {
		return fmt.Errorf("build removal plan: %w", err)
	}
	if len(groups) == 0 {
		fmt.Fprintf(out, "\nnothing to remove.\n")
		return nil
	}

	fmt.Fprintf(out, "\n── local removal ──────────────────────────────────────────\n")
	confirm := func(class attic.RemovalClass, items []attic.RemovalItem, totalBytes int64, remoteNote string) bool {
		fmt.Fprintf(out, "\n%s: %d file(s), %s\n", class.Label(), len(items), humanBytesCLI(totalBytes))
		fmt.Fprintf(out, "  %s\n", remoteNote)
		if assumeYes {
			fmt.Fprintf(out, "  --yes: removing without prompt\n")
			return true
		}
		return promptYesNo(cmd, fmt.Sprintf("  remove %d local file(s) [%s]? [y/N] ", len(items), class.Label()))
	}

	// Leg (c) downloads the tar to a temp dir OUTSIDE the manifest root (the
	// design forbids extracting inside root). os.MkdirTemp's default system temp
	// dir is outside root; pass it explicitly so it is unambiguous and cleaned up.
	workDir, err := os.MkdirTemp("", "mus-attic-streamback-")
	if err != nil {
		return fmt.Errorf("temp dir for tar stream-back: %w", err)
	}
	defer os.RemoveAll(workDir)

	results, err := attic.VerifyThenRemove(cmd.Context(), groups,
		removalBackend{c: env.iron}, attic.RemovalOptions{
			Confirm:      confirm,
			ELNConfirmed: env.elnConfirmed,
			WorkDir:      workDir,
		})
	if err != nil {
		return fmt.Errorf("removal: %w", err)
	}

	anyRemoved := false
	for _, r := range results {
		switch {
		case !r.Verified:
			fmt.Fprintf(out, "✗ [%s] WITHHELD (verification failed) — %d file(s) kept\n", r.Group.Label(), len(r.Skipped))
			for _, p := range r.Problems {
				fmt.Fprintf(out, "    - %s\n", p)
			}
		case !r.Confirmed:
			fmt.Fprintf(out, "– [%s] declined — %d file(s) kept\n", r.Group.Label(), len(r.Skipped))
		default:
			anyRemoved = anyRemoved || len(r.Removed) > 0
			fmt.Fprintf(out, "✓ [%s]: removed %d file(s)", r.Group.Label(), len(r.Removed))
			if len(r.Skipped) > 0 {
				fmt.Fprintf(out, " (%d kept)", len(r.Skipped))
			}
			fmt.Fprintln(out)
			for _, p := range r.Problems {
				fmt.Fprintf(out, "    ! %s\n", p)
			}
		}
	}

	// Prune directories left empty by removal ("dirs removed only when empty").
	if anyRemoved {
		var removedRels []string
		for _, r := range results {
			removedRels = append(removedRels, r.Removed...)
		}
		if pruned := attic.PruneEmptyDirs(m.Root, removedRels); len(pruned) > 0 {
			fmt.Fprintf(out, "  pruned %d empty director(ies)\n", len(pruned))
		}
	}

	logPath, err := attic.WriteApplyLog(m.Root, results, nil)
	if err != nil {
		fmt.Fprintf(out, "⚠ could not write apply-log: %v\n", err)
	} else {
		fmt.Fprintf(out, "  apply-log: %s\n", logPath)
	}

	// Remove-phase apply-log POST to the site (best-effort; local log is truth).
	postApplyLog(cmd, folderAbs, m, attic.PhaseRemove, attic.BuildRemoveApplyLog(m, results))

	// Re-render the ELN section as removed (idempotent: same title, updates in
	// place; sample already exists so skip re-registration). Only if something was
	// actually removed — otherwise the section's "present" line is still correct.
	if anyRemoved {
		_, err := attic.RunELNReport(m, up, elnBackend{c: env.eln}, attic.ELNReportOptions{
			SampleTypeName: env.sampleType,
			Removed:        true,
			SkipSample:     true,
		})
		if err != nil {
			fmt.Fprintf(out, "⚠ ELN section not updated to 'removed': %v (re-run apply --remove to retry)\n", err)
		} else {
			fmt.Fprintf(out, "✓ ELN section updated: local copy removed\n")
		}
	}

	fmt.Fprintf(out, "\nremoval complete.\n")
	return nil
}

// postApplyLog sends an apply-log body to the attic site for one phase. It is a
// best-effort audit step: any failure warns and is swallowed, because the local
// apply-log.tsv and ManGO are the source of truth. A missing key or an empty
// folderAbs (realPathAbs failed) simply skips the POST with a note.
func postApplyLog(cmd *cobra.Command, folderAbs string, m *attic.Manifest, phase attic.ApplyLogPhase, body string) {
	errw := cmd.ErrOrStderr()
	if folderAbs == "" {
		fmt.Fprintf(errw, "mus attic: skipping %s apply-log POST (folder path unresolved)\n", phase)
		return
	}
	manifestSha := ""
	if m.Dir != "" {
		if sum, err := fileSha256Hex(filepath.Join(m.Dir, "manifest.json")); err == nil {
			manifestSha = sum
		}
	}
	resp, err := attic.PostApplyLog(cmd.Context(), folderAbs, phase, body, attic.ApplyLogPostOptions{
		ManifestSha256: manifestSha,
		Warnf: func(format string, args ...any) {
			fmt.Fprintf(errw, "mus attic: "+format+"\n", args...)
		},
	})
	if err != nil {
		fmt.Fprintf(errw, "mus attic: %s apply-log POST failed (%v) — site status not updated; local apply-log is the record\n", phase, err)
		return
	}
	dup := ""
	if resp.Duplicate {
		dup = " (already recorded)"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "  site apply-log: %s phase recorded — %d done, %d skipped, %d failed%s\n",
		resp.Phase, resp.Done, resp.Skipped, resp.Failed, dup)
}

// promptYesNo reads a y/N answer from stdin. A non-TTY / closed stdin reads as
// "no" (safe default) — scripted callers must pass --yes to delete.
func promptYesNo(cmd *cobra.Command, prompt string) bool {
	fmt.Fprint(cmd.OutOrStdout(), prompt)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// removalBackend adapts *iron.Client to attic.RemovalBackend (read-only:
// existence + checksum + download). It is the same iron handle the upload used.
type removalBackend struct{ c *iron.Client }

func (b removalBackend) Exists(ctx context.Context, remote string) (bool, error) {
	return b.c.Exists(ctx, remote)
}
func (b removalBackend) Checksum(ctx context.Context, remote string) (string, error) {
	return b.c.Checksum(ctx, remote)
}
func (b removalBackend) Download(ctx context.Context, remote, local string) error {
	// VerifyChecksum on: iron also round-trips the object checksum on the pull, an
	// extra guard atop leg (c)'s own stream hashing.
	return b.c.Download(ctx, remote, local, iron.DownloadOpts{VerifyChecksum: true})
}

// humanBytesCLI formats a byte count for CLI output, mirroring the attic
// package's internal humanBytes (not exported).
func humanBytesCLI(n int64) string {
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

func newAtticFetchCmd() *cobra.Command {
	var destDir string
	var archive string
	cmd := &cobra.Command{
		Use:   "fetch [DIR]",
		Short: "download the keyed apply manifest for a folder from the attic site",
		Long: "mus attic fetch reads the per-harvest key from ~/.config/attic/keys/,\n" +
			"downloads the apply manifest for the folder from attic.fie.rs, verifies\n" +
			"the retrieval key against the bundle, and extracts it locally. Print the\n" +
			"extracted directory; pass it to `mus attic check/apply --manifest-dir`.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			abs, err := os.Stat(dir)
			if err != nil {
				return fmt.Errorf("stat %s: %w", dir, err)
			}
			if !abs.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
			// Resolve symlinks so the key-root match is against the real path.
			folderAbs, err := realPathAbs(dir)
			if err != nil {
				return err
			}

			res, err := attic.Fetch(cmd.Context(), folderAbs, attic.FetchOptions{
				DestDir: destDir,
				Archive: archive,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "fetched manifest for archive %s (folder %s)\n", res.Archive, res.Folder)
			fmt.Fprintf(out, "  key file: %s\n", res.KeyFile)
			fmt.Fprintf(out, "  %d bytes extracted to:\n", res.Bytes)
			fmt.Fprintf(out, "  %s\n", res.Dir)
			fmt.Fprintf(out, "\nnext: mus attic check --manifest-dir %s\n", res.Dir)
			return nil
		},
	}
	cmd.Flags().StringVar(&destDir, "dest", "", "extract into this directory (default: a fresh temp dir)")
	cmd.Flags().StringVar(&archive, "archive", "", "archive id to fetch (required only if the key covers several)")
	return cmd
}

// realPathAbs returns the absolute, symlink-resolved path of dir.
func realPathAbs(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("absolute path of %s: %w", dir, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// A plain directory with no symlink component: the absolute path is correct.
		return abs, nil
	}
	return resolved, nil
}
