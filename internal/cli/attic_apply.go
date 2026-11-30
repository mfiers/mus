// Package cli — `mus attic apply` and `mus attic fetch`.
package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"codeberg.org/mfiers/mus/internal/attic"
	"codeberg.org/mfiers/mus/internal/config"
	"codeberg.org/mfiers/mus/internal/defaults"
	"codeberg.org/mfiers/mus/internal/eln"
	"codeberg.org/mfiers/mus/internal/iron"
)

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
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "back the folder up to ManGO + ELN (dry-run by default; --remove to delete local after)",
		Long: "mus attic apply runs check first, then (dry-run by default) shows the\n" +
			"backup plan: one tar.gz for the folder, the ELN report, the signpost\n" +
			"files. Without --remove it uploads + reports but deletes nothing. With\n" +
			"--remove it additionally triple-checks every file and, after your OK,\n" +
			"removes the local copies.",
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := loadManifestForCLI(manifestDir)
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

			// --remove is a separate, harder-gated step not wired here yet.
			if remove {
				return fmt.Errorf("--remove is not yet implemented; run without --remove to back up first")
			}

			// Real apply, backup half: pack + upload + verify + AVUs + signposts.
			// ELN report is the next step and is not posted yet.
			return runAtticUpload(cmd, m, plan, skipDiskScan)
		},
	}
	cmd.Flags().StringVar(&manifestDir, "manifest-dir", "", "path to an extracted apply manifest directory")
	cmd.Flags().BoolVar(&dryRun, "dry-run", true, "show the plan without uploading, reporting or removing (default)")
	cmd.Flags().BoolVar(&remove, "remove", false, "after a verified backup, remove the local copies (triple-checked, interactive)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the interactive confirmation (still requires every check to pass)")
	cmd.Flags().BoolVar(&skipDiskScan, "skip-disk-scan", false, "skip reconciling against the folder on disk (NOT for live runs)")
	_ = yes
	return cmd
}

// runAtticUpload executes the backup half of apply against the real iRODS via
// iron: pack one tar, upload it to the data_project's ManGO path, verify the
// checksum, stamp review AVUs + group ACL, and leave the local signposts. It
// does NOT post to the ELN or remove anything — both are later steps.
func runAtticUpload(cmd *cobra.Command, m *attic.Manifest, plan *attic.Plan, skipDiskScan bool) error {
	out := cmd.OutOrStdout()

	ironClient, err := iron.New()
	if err != nil {
		return fmt.Errorf("iron unavailable (needed for upload): %w", err)
	}

	// Resolve the iRODS group ACL from the folder cascade, falling back to the
	// baked-in default. An explicit empty value opts out.
	group := defaults.IRODSGroup
	if env, err := config.Load(m.Root); err == nil && env.Has("irods_group") {
		group = env.String("irods_group")
	}

	// ELN client (for the sidecar uploader name and the backup report). The
	// report requires it; without it we refuse real apply, because a backup
	// that isn't recorded in the ELN is not the deliverable.
	elnClient, err := openELN()
	if err != nil {
		return fmt.Errorf("ELN unavailable (needed for the backup report): %w — run `mus eln login`", err)
	}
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
		return err
	}

	fmt.Fprintf(out, "✓ uploaded %d members, %s\n", res.MemberCount, humanBytesCLI(res.TarSize))
	fmt.Fprintf(out, "  remote:   %s\n", res.RemoteTar)
	fmt.Fprintf(out, "  sha256:   %s (verified against remote)\n", res.TarSha256)
	fmt.Fprintf(out, "  sidecar:  %s\n", res.SidecarPath)
	fmt.Fprintf(out, "  members:  %s\n", res.MemberIndex)
	if res.GroupACLError != "" {
		fmt.Fprintf(out, "  ⚠ group ACL (%s) not stamped: %s\n", group, res.GroupACLError)
	}

	// ELN backup report: one readable section + one sample for the tar.
	sampleType := "Data"
	if env, err := config.Load(m.Root); err == nil && env.Has("eln_sample_type") {
		sampleType = env.String("eln_sample_type")
	}
	fmt.Fprintf(out, "\nposting ELN backup report to experiment %s …\n", m.ELN.ExperimentID)
	rep, err := attic.RunELNReport(m, res, elnBackend{c: elnClient}, attic.ELNReportOptions{SampleTypeName: sampleType})
	if err != nil {
		// The bytes are safely on ManGO and verified; a failed report must not
		// read as a failed backup. Report loudly but exit success.
		fmt.Fprintf(out, "  ⚠ ELN report failed: %v\n", err)
		fmt.Fprintf(out, "    (backup is safe on ManGO; re-run apply to retry the report — it is idempotent)\n")
		return nil
	}
	verb := "created"
	if rep.Updated {
		verb = "updated"
	}
	fmt.Fprintf(out, "✓ ELN section %s (journal %d)\n", verb, rep.SectionJournalID)
	if rep.SampleID != 0 {
		fmt.Fprintf(out, "  sample:   %d linked to section %d\n", rep.SampleID, rep.SampleSectionID)
	} else if rep.SampleWarning != "" {
		fmt.Fprintf(out, "  ⚠ sample not registered: %s\n", rep.SampleWarning)
	}

	fmt.Fprintf(out, "\nbackup complete. Local removal (--remove) is a separate, gated step (not yet run).\n")
	return nil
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
	cmd := &cobra.Command{
		Use:   "fetch [DIR]",
		Short: "download the keyed apply manifest for a folder from the attic site",
		Long: "mus attic fetch reads the per-harvest key from ~/.config/attic/keys/,\n" +
			"downloads the apply manifest for the folder from attic.fie.rs, verifies\n" +
			"the key, and extracts it locally for check/apply.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return fmt.Errorf("mus attic fetch is not yet implemented (build in progress; use --manifest-dir meanwhile)")
		},
	}
	return cmd
}
