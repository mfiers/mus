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

// atticManifestSource is how check/apply obtain a manifest: either an explicit
// --manifest-dir (used verbatim, no network) or a folder whose cached manifest
// is used, auto-fetched into <folder>/.attic when missing or stale.
type atticManifestSource struct {
	manifestDir string // explicit --manifest-dir, or ""
	folder      string // positional DIR (default "."); the folder to back up
	refresh     bool   // --refresh: force re-fetch even if a current cache exists
}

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

// loadManifestForCLI resolves the manifest for check/apply. With --manifest-dir
// it loads that directory verbatim (no network). Otherwise it uses the folder's
// <folder>/.attic cache, auto-fetching from attic.fie.rs when the cache is
// missing, stale, or its freshness cannot be confirmed (warning that a fetch may
// take a while). Centralised so both commands behave identically.
func loadManifestForCLI(cmd *cobra.Command, src atticManifestSource) (*attic.Manifest, error) {
	folderAbs := ""
	if src.manifestDir == "" {
		abs, err := realPathAbs(src.folder)
		if err != nil {
			return nil, err
		}
		folderAbs = abs
	}
	return attic.ResolveManifest(cmd.Context(), attic.ResolveOptions{
		ManifestDir: src.manifestDir,
		FolderAbs:   folderAbs,
		Refresh:     src.refresh,
		Warnf: func(format string, args ...any) {
			fmt.Fprintf(cmd.ErrOrStderr(), "mus attic: "+format+"\n", args...)
		},
	})
}

func newAtticCheckCmd() *cobra.Command {
	var manifestDir string
	var forRemove bool
	var skipDiskScan bool
	var refresh bool
	cmd := &cobra.Command{
		Use:   "check [DIR]",
		Short: "verify an apply manifest against the folder on disk (read-only)",
		Long: "mus attic check verifies that an apply manifest is final and\n" +
			"self-consistent, that its bundle files are intact, and that every file\n" +
			"under the folder is accounted for in exactly one unit and unchanged\n" +
			"since harvest. It never modifies anything. Exit non-zero on any problem.\n\n" +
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
	cmd.Flags().StringVar(&manifestDir, "manifest-dir", "", "use this extracted manifest dir verbatim (skip the cache + auto-fetch)")
	cmd.Flags().BoolVar(&forRemove, "for-remove", false, "apply the stricter gates required before --remove (checksums true, full sha verification)")
	cmd.Flags().BoolVar(&skipDiskScan, "skip-disk-scan", false, "skip reconciling against the folder on disk (manifest-level checks only; NOT for live runs)")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "force re-fetch of the manifest even if a current cache exists")
	return cmd
}
