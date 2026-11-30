package attic

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"codeberg.org/mfiers/mus/internal/eln"
)

// ELNBackend is the narrow slice of eln.Client the attic report needs. As with
// IRODSBackend, defining it here keeps RunELNReport unit-testable without a live
// ELN — a fake backend stands in. *eln.Client satisfies it via elnBackend in
// the CLI.
type ELNBackend interface {
	// ListSections returns the experiment's sections (header + type + journal id).
	ListSections(expID int64) ([]eln.ExperimentSection, error)
	// CreateComment creates a COMMENT section with the given HTML body and returns its journal id.
	CreateComment(expID int64, title, htmlBody string) (int64, error)
	// UpdateSection replaces the HTML body of an existing section.
	UpdateSection(journalID int64, htmlBody string) error
	// FindSampleType resolves a sample-type name to its definition.
	FindSampleType(name string) (*eln.SampleType, error)
	// ListSampleTypeMetas returns the meta-field definitions on a sample type.
	ListSampleTypeMetas(sampleTypeID int64) ([]eln.SampleTypeMeta, error)
	// CreateSample creates a sample and returns it.
	CreateSample(req eln.CreateSampleReq) (*eln.Sample, error)
	// CreateSamplesSection creates a SAMPLESOUT section and returns its journal id.
	CreateSamplesSection(expID int64, header string) (int64, error)
	// LinkSamples links sample ids into a section.
	LinkSamples(journalID int64, sampleIDs []int64) error
}

// ELNReportResult records what the report step produced, so a later --remove
// can find the section to fill in the "local copy" line and verify the sample.
type ELNReportResult struct {
	ExperimentID     int64
	SectionJournalID int64 // the readable COMMENT section
	SectionTitle     string
	SampleID         int64  // the tar sample (0 if sample registration was skipped)
	SampleSectionID  int64  // the SAMPLESOUT section the sample was linked into
	Updated          bool   // true if an existing section was updated rather than created
	SampleWarning    string // non-empty if sample registration failed (non-fatal)
}

// ELNReportOptions configures the report.
type ELNReportOptions struct {
	// SampleTypeName is the eLabNext sample type for the tar sample (default "Data").
	SampleTypeName string
	// Removed renders the section's "local copy" line as removed rather than
	// still-present. The CLI sets this on the post-removal re-render; the section
	// is updated in place (same title), so the single comment reflects final state.
	Removed bool
	// SkipSample suppresses tar-sample registration. The removal re-render sets
	// this so it only refreshes the readable section and does not create a second
	// duplicate sample.
	SkipSample bool
	// Now overrides time.Now (tests).
	Now func() time.Time
}

func (o ELNReportOptions) sampleType() string {
	if strings.TrimSpace(o.SampleTypeName) != "" {
		return o.SampleTypeName
	}
	return "Data"
}

func (o ELNReportOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// atticSectionTitle is the COMMENT section header the report writes/updates.
// Keyed on the archive so re-running apply updates the same section rather than
// stacking duplicates.
func atticSectionTitle(archive string) string {
	return "Attic backup — " + archive
}

// RunELNReport posts (or updates) the readable backup section on the manifest's
// ELN experiment and registers one sample for the uploaded tar. It is idempotent
// on the section (keyed by title). Sample-registration failure is non-fatal and
// recorded in the result — the backup itself already succeeded.
//
// The experiment id comes from the manifest ELN; a zero/invalid id is an error
// (the caller gates on this — real apply refuses an empty eln_experiment_id).
func RunELNReport(m *Manifest, up *UploadResult, backend ELNBackend, opts ELNReportOptions) (*ELNReportResult, error) {
	expID := parseExperimentID(m.ELN.ExperimentID)
	if expID == 0 {
		return nil, fmt.Errorf("manifest eln.experiment_id %q is empty or unparseable — cannot post ELN report", m.ELN.ExperimentID)
	}

	title := atticSectionTitle(m.Archive)
	body := renderReportHTML(m, up, opts.now(), opts.Removed)

	result := &ELNReportResult{ExperimentID: expID, SectionTitle: title}

	// Idempotency: reuse an existing section with this title.
	sections, err := backend.ListSections(expID)
	if err != nil {
		return nil, fmt.Errorf("list ELN sections for experiment %d: %w", expID, err)
	}
	var existing int64
	for _, s := range sections {
		if s.SectionType == "COMMENT" && s.SectionHeader == title {
			existing = s.ExpJournalID
			break
		}
	}
	if existing != 0 {
		if err := backend.UpdateSection(existing, body); err != nil {
			return nil, fmt.Errorf("update ELN section %d: %w", existing, err)
		}
		result.SectionJournalID = existing
		result.Updated = true
	} else {
		jid, err := backend.CreateComment(expID, title, body)
		if err != nil {
			return nil, fmt.Errorf("create ELN section: %w", err)
		}
		result.SectionJournalID = jid
	}

	// Register one sample for the tar. Non-fatal: the backup is already done and
	// reported in the section above; a sample failure must not sink apply. Skipped
	// on the post-removal re-render (the sample already exists from the backup
	// pass; re-creating it would duplicate the record).
	if !opts.SkipSample {
		sampleID, sampleSection, err := registerTarSample(m, up, expID, backend, opts)
		if err != nil {
			result.SampleWarning = err.Error()
		} else {
			result.SampleID = sampleID
			result.SampleSectionID = sampleSection
		}
	}

	return result, nil
}

// registerTarSample creates one sample for the uploaded tar and links it into a
// fresh SAMPLESOUT section. Autofills whichever of mus's known meta fields the
// tenant has declared on the sample type (path, sha256sum, size_bytes, ...).
func registerTarSample(m *Manifest, up *UploadResult, expID int64, backend ELNBackend, opts ELNReportOptions) (sampleID, sectionID int64, err error) {
	st, err := backend.FindSampleType(opts.sampleType())
	if err != nil {
		return 0, 0, fmt.Errorf("sample type %q: %w", opts.sampleType(), err)
	}
	declared := map[string]string{} // key → sampleDataType
	if metas, merr := backend.ListSampleTypeMetas(st.ID); merr == nil {
		for _, meta := range metas {
			declared[meta.Key] = meta.SampleDataType
		}
	}

	want := map[string]string{
		"path":        up.RemoteTar,
		"sha256sum":   up.TarSha256,
		"sha256":      up.TarSha256,
		"size_bytes":  fmt.Sprintf("%d", up.TarSize),
		"size":        fmt.Sprintf("%d", up.TarSize),
		"upload_date": up.UploadedAt.UTC().Format(time.RFC3339),
		"kind":        "attic-archive",
	}
	var metas []eln.SampleMetaNew
	for key, value := range want {
		if dt, ok := declared[key]; ok {
			metas = append(metas, eln.SampleMetaNew{Key: key, SampleDataType: dt, Value: value})
		}
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].Key < metas[j].Key })

	note := fmt.Sprintf("Attic backup archive.\niRODS: %s\nsha256: %s\nsize: %d bytes\nmembers: %d",
		up.RemoteTar, up.TarSha256, up.TarSize, up.MemberCount)

	sample, err := backend.CreateSample(eln.CreateSampleReq{
		SampleTypeID: st.ID,
		Name:         m.Archive,
		Description:  "attic backup archive for " + m.Archive,
		Note:         note,
		SampleMetas:  metas,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("create sample: %w", err)
	}

	sectionID, err = backend.CreateSamplesSection(expID, "Attic archive")
	if err != nil {
		// Sample exists but couldn't be linked; surface so the caller warns.
		return sample.ID, 0, fmt.Errorf("create samples section: %w", err)
	}
	if err := backend.LinkSamples(sectionID, []int64{sample.ID}); err != nil {
		return sample.ID, sectionID, fmt.Errorf("link sample to section: %w", err)
	}
	return sample.ID, sectionID, nil
}

// parseExperimentID extracts the REST experiment id from the manifest's
// (possibly long-form) eln_experiment_id string, applying eln.FixExperimentID.
// Returns 0 if the string is empty or not an integer.
func parseExperimentID(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	var n int64
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int64(r-'0')
	}
	if n == 0 {
		return 0
	}
	return eln.FixExperimentID(n)
}

// renderReportHTML renders the readable backup section. removed=false while the
// local data is still present; --remove re-renders with removed=true to fill the
// "local copy" line.
func renderReportHTML(m *Manifest, up *UploadResult, when time.Time, removed bool) string {
	var b strings.Builder
	esc := html.EscapeString

	b.WriteString("<h3>Attic backup</h3>")

	// Front page (from the manifest's frontpage.md if present), as a lead-in.
	if fp := readFrontpage(m); fp != "" {
		b.WriteString("<p>" + esc(fp) + "</p>")
	}

	// Backup facts table.
	b.WriteString("<table border=\"1\" cellpadding=\"4\" cellspacing=\"0\">")
	rowf := func(k, v string) {
		b.WriteString("<tr><td><b>" + esc(k) + "</b></td><td>" + esc(v) + "</td></tr>")
	}
	rowf("archive", m.Archive)
	rowf("data_project", m.ELN.DataProject)
	if up != nil {
		rowf("iRODS path", up.RemoteTar)
		rowf("sha256", up.TarSha256)
		rowf("size", humanBytes(up.TarSize))
		rowf("members", fmt.Sprintf("%d", up.MemberCount))
		rowf("backed up", up.UploadedAt.UTC().Format(time.RFC3339))
	}
	if removed {
		rowf("local copy", "removed "+when.UTC().Format(time.RFC3339))
	} else {
		rowf("local copy", "present (not yet removed)")
	}
	b.WriteString("</table>")

	// Reviewers.
	if names := reviewerNames(m); len(names) > 0 {
		b.WriteString("<p><b>Reviewed by:</b> " + esc(strings.Join(names, ", ")) + "</p>")
	}

	// Per-unit contents.
	b.WriteString("<h4>Contents</h4><ul>")
	for _, a := range sortedActions(m) {
		line := fmt.Sprintf("%s — %s (%s, %d file(s), %s)",
			a.Action.Label(), a.Path, a.Kind, a.FileCount, humanBytes(a.Bytes))
		if a.Message != "" {
			line += ": " + a.Message
		}
		b.WriteString("<li>" + esc(line) + "</li>")
	}
	b.WriteString("</ul>")

	return b.String()
}

// readFrontpage returns the manifest's frontpage.md text, or "" if absent.
func readFrontpage(m *Manifest) string {
	if m.Dir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(m.Dir, "frontpage.md"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func reviewerNames(m *Manifest) []string {
	var names []string
	for _, r := range m.Reviewers {
		if n := strings.TrimSpace(r.Name); n != "" {
			names = append(names, n)
		}
	}
	return names
}

func sortedActions(m *Manifest) []ActionRow {
	rows := append([]ActionRow(nil), m.Actions...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Path < rows[j].Path })
	return rows
}
