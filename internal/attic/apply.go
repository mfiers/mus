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

	fmt.Fprintf(&b, "Attic apply plan — %s\n\n", p.Archive)

	// Facts as an aligned key/value table.
	kv := func(k, v string) { fmt.Fprintf(&b, "  %-13s %s\n", k, v) }
	kv("root", p.Root)
	kv("data_project", fmt.Sprintf("%s  (year %s)", p.DataProject, p.Year))
	kv("ELN", fmt.Sprintf("experiment %s  %q", p.ELNExperiment, p.ELNName))
	if p.WriteReadme {
		kv("README", "write "+p.ReadmeTarget)
	} else {
		kv("README", "leave as-is (already present / not requested)")
	}

	// Backup tar: name on its own line, destination wrapped and indented under it.
	fmt.Fprintf(&b, "\n  backup tar    %s\n", p.TarBasename)
	fmt.Fprintf(&b, "    → %s\n", p.RemoteTar)

	// File breakdown as a boxed, right-aligned table.
	type row struct {
		label string
		files int
		bytes int64
	}
	rows := []row{{ActionUpload.Label(), p.UploadFiles, p.UploadBytes}}
	if len(p.RmPaths) > 0 {
		rows = append(rows, row{ActionRm.Label(), len(p.RmPaths), 0})
	}
	rows = append(rows, row{ActionDelete.Label(), len(p.DeletePaths), 0})
	labelWidth := 0
	for _, r := range rows {
		if len(r.label) > labelWidth {
			labelWidth = len(r.label)
		}
	}
	fmt.Fprintf(&b, "\n")
	for _, r := range rows {
		size := humanBytes(r.bytes)
		if r.bytes == 0 {
			size = "—"
		}
		fmt.Fprintf(&b, "  %-*s  %7d files  %10s\n", labelWidth, r.label, r.files, size)
	}

	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "  ⚠ %s\n", w)
	}

	fmt.Fprintf(&b, "\n")
	if remove {
		fmt.Fprintf(&b, "  --remove: after a verified backup, would remove %d local file(s)\n",
			p.UploadFiles+len(p.DeletePaths)+len(p.RmPaths))
	} else {
		fmt.Fprintf(&b, "  dry run — pass --remove to also delete local copies after verification\n")
	}
	return b.String()
}
