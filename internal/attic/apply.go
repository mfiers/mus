package attic

import (
	"fmt"
	"path/filepath"
	"strings"

	"codeberg.org/mfiers/mus/internal/dataproject"
)

// warnBytesThreshold is the archive size above which mus warns (Mark's rule).
const warnBytesThreshold = 100 * 1024 * 1024 * 1024 // 100 GB

// Plan is the computed backup plan for a manifest: what the tar will contain,
// where it lands on iRODS, which ELN experiment is reported to, which files are
// removed, and any warnings. It is produced from the manifest alone (no side
// effects) and is what a dry run prints.
type Plan struct {
	Archive       string
	Root          string
	DataProject   string
	Year          string
	ELNExperiment string
	ELNName       string

	TarBasename string
	RemoteDir   string // <home>/projects/<year>/<dp>
	RemoteTar   string // RemoteDir/TarBasename
	UploadFiles int
	UploadBytes int64

	DeletePaths []string // delete-unit paths (removed with --remove)
	RmPaths     []string // rm-unit paths (pointer + remove with --remove)

	WriteReadme  bool   // whether apply would write the README
	ReadmeTarget string // where, if WriteReadme
	Warnings     []string
}

// BuildPlan computes the backup plan from a verified manifest. irodsHome is the
// zone home (e.g. defaults.IRODSHome); the remote path follows mus's standard
// projects/<year>/<dp>/ layout. BuildPlan does not touch iRODS or the disk.
func BuildPlan(m *Manifest, irodsHome string) (*Plan, error) {
	dp := strings.TrimSpace(m.ELN.DataProject)
	if dp == "" {
		return nil, fmt.Errorf("manifest eln.data_project is empty")
	}
	if err := dataproject.ValidateName(dp); err != nil {
		return nil, fmt.Errorf("manifest data_project %q: %w", dp, err)
	}
	year := dataproject.Year(dp)
	if year == "" {
		return nil, fmt.Errorf("could not extract year from data_project %q", dp)
	}

	p := &Plan{
		Archive:       m.Archive,
		Root:          m.Root,
		DataProject:   dp,
		Year:          year,
		ELNExperiment: strings.TrimSpace(m.ELN.ExperimentID),
		ELNName:       m.ELN.ExperimentName,
		TarBasename:   m.Archive + ".tar.gz",
	}
	home := strings.TrimRight(irodsHome, "/")
	p.RemoteDir = home + "/projects/" + year + "/" + dp
	p.RemoteTar = p.RemoteDir + "/" + p.TarBasename

	// Tally upload members and collect delete/rm paths.
	action := map[string]Action{}
	for _, a := range m.Actions {
		action[a.UnitID] = a.Action
	}
	for _, f := range m.Files {
		switch action[f.UnitID] {
		case ActionUpload:
			p.UploadFiles++
			p.UploadBytes += f.Size
		case ActionDelete:
			p.DeletePaths = append(p.DeletePaths, f.Path)
		case ActionRm:
			p.RmPaths = append(p.RmPaths, f.Path)
		}
	}

	// README: write only when the site says it is NOT already present and
	// never_overwrite allows it (the target must also be absent on disk — that
	// is checked at apply time, not here).
	if !m.Frontpage.AlreadyPresent && m.Frontpage.ReadmeTarget != "" {
		p.WriteReadme = true
		p.ReadmeTarget = m.Frontpage.ReadmeTarget
	}

	if p.UploadBytes > warnBytesThreshold {
		p.Warnings = append(p.Warnings, fmt.Sprintf("archive is %s (> 100 GB)", humanBytes(p.UploadBytes)))
	}
	p.Warnings = append(p.Warnings, m.Warnings...)

	return p, nil
}

// ReadmeDestination returns the on-disk path where the README would be written,
// honouring the "never overwrite README.md" rule: if ReadmeTarget exists, the
// text goes to README.attic.md instead; the caller still never overwrites.
func (p *Plan) ReadmeDestination() string {
	return filepath.Join(p.Root, p.ReadmeTarget)
}

// Summary renders the dry-run plan.
func (p *Plan) Summary(remove bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "attic apply plan for %s\n", p.Archive)
	fmt.Fprintf(&b, "  root:         %s\n", p.Root)
	fmt.Fprintf(&b, "  data_project: %s (year %s)\n", p.DataProject, p.Year)
	fmt.Fprintf(&b, "  ELN:          experiment %s %q\n", p.ELNExperiment, p.ELNName)
	fmt.Fprintf(&b, "  backup tar:   %s\n", p.TarBasename)
	fmt.Fprintf(&b, "                → %s\n", p.RemoteTar)
	fmt.Fprintf(&b, "                %d files, %s\n", p.UploadFiles, humanBytes(p.UploadBytes))
	if p.WriteReadme {
		fmt.Fprintf(&b, "  README:       write %s\n", p.ReadmeTarget)
	} else {
		fmt.Fprintf(&b, "  README:       leave as-is (already present / not requested)\n")
	}
	fmt.Fprintf(&b, "  %s: %d unit(s) — junk, thrown away with no remote copy\n", ActionDelete.Label(), len(p.DeletePaths))
	if len(p.RmPaths) > 0 {
		fmt.Fprintf(&b, "  %s: %d unit(s) — local copy dropped (verified remote copy exists)\n", ActionRm.Label(), len(p.RmPaths))
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "  ⚠ %s\n", w)
	}
	if remove {
		fmt.Fprintf(&b, "  --remove:     after a verified backup, would remove %d local file(s)\n",
			p.UploadFiles+len(p.DeletePaths)+len(p.RmPaths))
	} else {
		fmt.Fprintf(&b, "  (dry run — pass --remove to also delete local copies after verification)\n")
	}
	return b.String()
}
