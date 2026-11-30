// Package cli — `mus attic` (fetch / check / apply).
//
// `mus attic` executes an apply manifest produced by the attic review site
// (attic.fie.rs) once a legacy data-machine folder has been reviewed and marked
// Ready: it fetches the keyed manifest, verifies it against the folder on disk,
// backs the kept files up to ManGO as one tar per ELN experiment, writes an ELN
// backup report, and — only after a hard triple check and the operator's
// explicit OK — removes the local copies.
//
// Safety posture (see internal/attic): dry-run by default; real upload needs a
// final manifest; removal needs --remove, a true `checksums` flag, the triple
// check, and interactive confirmation. See doc/attic_apply_design.md.
package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"codeberg.org/mfiers/mus/internal/attic"
)

func newAtticCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attic",
		Short: "execute an attic apply manifest (backup + ELN + removal)",
		Long: "mus attic fetches, verifies and executes a \"cleaning the attic\"\n" +
			"apply manifest: back kept files up to ManGO, report to the ELN, and\n" +
			"(only after a triple check and your OK) remove the local copies.",
	}
	cmd.AddCommand(
		newAtticCheckCmd(),
		newAtticApplyCmd(),
		newAtticFetchCmd(),
	)
	return cmd
}

// loadManifestForCLI resolves the manifest directory for check/apply. It is an
// explicit --manifest-dir; run `mus attic fetch` first to download+extract a
// bundle, then pass the printed directory here. Centralised so both commands
// behave identically.
func loadManifestForCLI(manifestDir string) (*attic.Manifest, error) {
	if manifestDir == "" {
		return nil, fmt.Errorf("--manifest-dir is required — run `mus attic fetch` first, then pass the directory it prints")
	}
	return attic.Load(manifestDir)
}

func newAtticCheckCmd() *cobra.Command {
	var manifestDir string
	var forRemove bool
	var skipDiskScan bool
	cmd := &cobra.Command{
		Use:   "check",
		Short: "verify an apply manifest against the folder on disk (read-only)",
		Long: "mus attic check verifies that an apply manifest is final and\n" +
			"self-consistent, that its bundle files are intact, and that every file\n" +
			"under the folder is accounted for in exactly one unit and unchanged\n" +
			"since harvest. It never modifies anything. Exit non-zero on any problem.",
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := loadManifestForCLI(manifestDir)
			if err != nil {
				return err
			}
			rep, err := attic.Check(m, attic.CheckOptions{
				ForRemove:    forRemove,
				SkipDiskScan: skipDiskScan,
			})
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), rep.Summary())
			if !rep.OK() {
				return fmt.Errorf("manifest check failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&manifestDir, "manifest-dir", "", "path to an extracted apply manifest directory")
	cmd.Flags().BoolVar(&forRemove, "for-remove", false, "apply the stricter gates required before --remove (checksums true, full sha verification)")
	cmd.Flags().BoolVar(&skipDiskScan, "skip-disk-scan", false, "skip reconciling against the folder on disk (manifest-level checks only; NOT for live runs)")
	return cmd
}
