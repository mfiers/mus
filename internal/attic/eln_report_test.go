package attic

import (
	"strings"
	"testing"
	"time"

	"codeberg.org/mfiers/mus/internal/eln"
)

// fakeELN records calls and lets tests seed existing sections / force failures.
type fakeELN struct {
	sections      []eln.ExperimentSection
	nextJID       int64
	created       map[int64]string // journal id → body (COMMENT sections created)
	updated       map[int64]string // journal id → new body
	sampleType    *eln.SampleType
	metas         []eln.SampleTypeMeta
	createdSample *eln.CreateSampleReq
	linkedTo      int64
	linkedIDs     []int64
	failSampleType bool
	failLink       bool
}

func newFakeELN() *fakeELN {
	return &fakeELN{
		nextJID:    1000,
		created:    map[int64]string{},
		updated:    map[int64]string{},
		sampleType: &eln.SampleType{ID: 7, Name: "Data"},
	}
}

func (f *fakeELN) ListSections(expID int64) ([]eln.ExperimentSection, error) {
	return f.sections, nil
}
func (f *fakeELN) CreateComment(expID int64, title, htmlBody string) (int64, error) {
	f.nextJID++
	jid := f.nextJID
	f.created[jid] = htmlBody
	f.sections = append(f.sections, eln.ExperimentSection{ExpJournalID: jid, SectionType: "COMMENT", SectionHeader: title})
	return jid, nil
}
func (f *fakeELN) UpdateSection(journalID int64, htmlBody string) error {
	f.updated[journalID] = htmlBody
	return nil
}
func (f *fakeELN) FindSampleType(name string) (*eln.SampleType, error) {
	if f.failSampleType {
		return nil, errTest
	}
	return f.sampleType, nil
}
func (f *fakeELN) ListSampleTypeMetas(id int64) ([]eln.SampleTypeMeta, error) {
	return f.metas, nil
}
func (f *fakeELN) CreateSample(req eln.CreateSampleReq) (*eln.Sample, error) {
	f.createdSample = &req
	return &eln.Sample{ID: 555, Name: req.Name, SampleTypeID: req.SampleTypeID}, nil
}
func (f *fakeELN) CreateSamplesSection(expID int64, header string) (int64, error) {
	f.nextJID++
	return f.nextJID, nil
}
func (f *fakeELN) LinkSamples(journalID int64, ids []int64) error {
	if f.failLink {
		return errTest
	}
	f.linkedTo = journalID
	f.linkedIDs = ids
	return nil
}

func reportTestInputs(t *testing.T) (*Manifest, *UploadResult) {
	t.Helper()
	m := &Manifest{
		FormatVersion: SupportedFormatVersion, Final: true, Checksums: true,
		Archive: "arch1908",
		ELN:     ELN{DataProject: "Hou2019", ExperimentID: "2020081", ExperimentName: "Attic test"},
		Reviewers: []Reviewer{{Name: "Mark Fiers"}},
		Actions: []ActionRow{
			{UnitID: "u1", Action: ActionUpload, Path: "a.txt", Kind: "file", FileCount: 1, Bytes: 5},
			{UnitID: "u2", Action: ActionDelete, Path: "junk~", Kind: "file", FileCount: 1, Bytes: 3, Message: "editor backup"},
		},
	}
	up := &UploadResult{
		RemoteTar:   "/gbiomed/home/BADS/projects/2019/Hou2019/arch1908.tar.gz",
		TarSha256:   "abc123",
		TarSize:     1024,
		MemberCount: 2,
		UploadedAt:  time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC),
	}
	return m, up
}

func TestRunELNReport_CreatesSectionAndSample(t *testing.T) {
	m, up := reportTestInputs(t)
	backend := newFakeELN()
	// Declare two meta fields so autofill has something to populate.
	backend.metas = []eln.SampleTypeMeta{
		{Key: "path", SampleDataType: "TEXT"},
		{Key: "sha256sum", SampleDataType: "TEXT"},
	}

	res, err := RunELNReport(m, up, backend, ELNReportOptions{})
	if err != nil {
		t.Fatalf("RunELNReport: %v", err)
	}
	if res.Updated {
		t.Error("Updated = true, want false (fresh section)")
	}
	if res.SectionJournalID == 0 {
		t.Fatal("no section journal id")
	}
	body := backend.created[res.SectionJournalID]
	for _, want := range []string{"arch1908", "Hou2019", up.RemoteTar, "abc123", "Mark Fiers", "present (not yet removed)", "a.txt", "junk~"} {
		if !strings.Contains(body, want) {
			t.Errorf("section body missing %q\n---\n%s", want, body)
		}
	}
	// Sample created and linked.
	if res.SampleID != 555 {
		t.Errorf("SampleID = %d, want 555", res.SampleID)
	}
	if backend.createdSample == nil || backend.createdSample.Name != "arch1908" {
		t.Errorf("sample not created with archive name: %+v", backend.createdSample)
	}
	// Only declared metas populated (path, sha256sum), not size_bytes etc.
	gotKeys := map[string]bool{}
	for _, meta := range backend.createdSample.SampleMetas {
		gotKeys[meta.Key] = true
	}
	if !gotKeys["path"] || !gotKeys["sha256sum"] {
		t.Errorf("declared metas not filled: %+v", backend.createdSample.SampleMetas)
	}
	if gotKeys["size_bytes"] {
		t.Error("undeclared meta size_bytes should NOT be sent")
	}
	if backend.linkedTo == 0 || len(backend.linkedIDs) != 1 || backend.linkedIDs[0] != 555 {
		t.Errorf("sample not linked: to=%d ids=%v", backend.linkedTo, backend.linkedIDs)
	}
}

func TestRunELNReport_IdempotentUpdatesExisting(t *testing.T) {
	m, up := reportTestInputs(t)
	backend := newFakeELN()
	title := atticSectionTitle(m.Archive)
	backend.sections = []eln.ExperimentSection{
		{ExpJournalID: 42, SectionType: "COMMENT", SectionHeader: title},
	}
	res, err := RunELNReport(m, up, backend, ELNReportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || res.SectionJournalID != 42 {
		t.Errorf("want update of section 42, got updated=%v jid=%d", res.Updated, res.SectionJournalID)
	}
	if _, ok := backend.updated[42]; !ok {
		t.Error("existing section 42 not updated")
	}
	if len(backend.created) != 0 {
		t.Error("a new section was created despite an existing one")
	}
}

func TestRunELNReport_EmptyExperimentIDRefused(t *testing.T) {
	m, up := reportTestInputs(t)
	m.ELN.ExperimentID = ""
	if _, err := RunELNReport(m, up, newFakeELN(), ELNReportOptions{}); err == nil {
		t.Fatal("empty experiment id must be refused")
	}
}

func TestRunELNReport_SampleFailureNonFatal(t *testing.T) {
	m, up := reportTestInputs(t)
	backend := newFakeELN()
	backend.failSampleType = true
	res, err := RunELNReport(m, up, backend, ELNReportOptions{})
	if err != nil {
		t.Fatalf("sample failure must not sink the report: %v", err)
	}
	if res.SectionJournalID == 0 {
		t.Error("section should still be created")
	}
	if res.SampleWarning == "" {
		t.Error("expected a SampleWarning")
	}
	if res.SampleID != 0 {
		t.Errorf("SampleID = %d, want 0 on failure", res.SampleID)
	}
}

func TestParseExperimentID(t *testing.T) {
	cases := map[string]bool{ // input → whether it should parse non-zero
		"2020081":         true,
		" 2020081 ":       true,
		"001000000002":    true, // long form; FixExperimentID strips it
		"":                false,
		"abc":             false,
		"20x8":            false,
	}
	for in, wantNonZero := range cases {
		got := parseExperimentID(in)
		if (got != 0) != wantNonZero {
			t.Errorf("parseExperimentID(%q) = %d, wantNonZero=%v", in, got, wantNonZero)
		}
	}
}
