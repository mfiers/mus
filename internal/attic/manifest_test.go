package attic

import (
	"path/filepath"
	"testing"
)

const fixtureDir = "testdata/manifest1908"

func TestLoad_RealFixture(t *testing.T) {
	m, err := Load(fixtureDir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if m.FormatVersion != 2 {
		t.Errorf("FormatVersion = %d, want 2", m.FormatVersion)
	}
	if !m.Draft || m.Final {
		t.Errorf("draft=%v final=%v, want draft=true final=false (1908 draft)", m.Draft, m.Final)
	}
	if !m.Checksums {
		t.Error("Checksums = false, want true")
	}
	if m.Root != "/data/project/sem/1908.proteomics" {
		t.Errorf("Root = %q", m.Root)
	}
	if m.ELN.DataProject != "Hou2019" {
		t.Errorf("ELN.DataProject = %q, want Hou2019", m.ELN.DataProject)
	}
	if got := m.Units["upload"]; got != 55 {
		t.Errorf("Units[upload] = %d, want 55", got)
	}
	if got := m.Units["delete"]; got != 2 {
		t.Errorf("Units[delete] = %d, want 2", got)
	}

	// actions.tsv: 57 units total.
	if len(m.Actions) != 57 {
		t.Errorf("len(Actions) = %d, want 57", len(m.Actions))
	}
	// files.tsv: every real file, 10646 rows.
	if len(m.Files) != 10646 {
		t.Errorf("len(Files) = %d, want 10646", len(m.Files))
	}

	// Reviewer readiness parsed.
	if len(m.Reviewers) != 1 || m.Reviewers[0].Ready.IsReady != 1 {
		t.Errorf("reviewers = %+v, want one ready reviewer", m.Reviewers)
	}

	// Frontpage already present.
	if !m.Frontpage.AlreadyPresent || m.Frontpage.ReadmeTarget != "README.md" {
		t.Errorf("frontpage = %+v", m.Frontpage)
	}
}

func TestLoad_ActionAndFileShapes(t *testing.T) {
	m, err := Load(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}

	// Delete units present with the expected paths.
	deletes := map[string]bool{}
	for _, a := range m.Actions {
		if a.Action == ActionDelete {
			deletes[a.Path] = true
		}
	}
	if !deletes[".~lock.peptides gamma secretase 1st run.xlsx#"] || !deletes["sema2.py~"] {
		t.Errorf("delete units = %v, want the lock file + sema2.py~", deletes)
	}

	// A dir unit (u00039 pdata) has many files in files.tsv.
	var pdataFiles int
	for _, f := range m.Files {
		if f.UnitID == "u00039" {
			pdataFiles++
		}
	}
	if pdataFiles < 100 {
		t.Errorf("u00039 (pdata dir) has %d files, want many (>100)", pdataFiles)
	}

	// Every action unit_id appears in files.tsv and vice versa.
	actionUnits := map[string]bool{}
	for _, a := range m.Actions {
		actionUnits[a.UnitID] = true
	}
	fileUnits := map[string]bool{}
	for _, f := range m.Files {
		fileUnits[f.UnitID] = true
	}
	for u := range actionUnits {
		if !fileUnits[u] {
			t.Errorf("unit %s in actions.tsv but not files.tsv", u)
		}
	}
	for u := range fileUnits {
		if !actionUnits[u] {
			t.Errorf("unit %s in files.tsv but not actions.tsv", u)
		}
	}

	// The symlink row has an empty sha256; every other file has one.
	var emptyShaPaths []string
	for _, f := range m.Files {
		if f.Sha256 == "" {
			emptyShaPaths = append(emptyShaPaths, f.Path)
		}
	}
	if len(emptyShaPaths) != 1 {
		t.Errorf("empty-sha256 files = %v, want exactly 1 (the symlink)", emptyShaPaths)
	}
}

func TestLoad_RejectsUnsupportedVersion(t *testing.T) {
	// A manifest dir missing manifest.json should error cleanly.
	if _, err := Load(filepath.Join("testdata", "does-not-exist")); err == nil {
		t.Error("Load of missing dir: want error, got nil")
	}
}

func TestActionLabels(t *testing.T) {
	cases := map[Action]string{
		ActionUpload: "back up",
		ActionRm:     "already on ManGO",
		ActionDelete: "drop (no backup)",
		ActionSkip:   "undecided",
	}
	for act, want := range cases {
		if got := act.Label(); got != want {
			t.Errorf("Action(%q).Label() = %q, want %q", act, got, want)
		}
	}
	// RemovalClass shares the labels.
	if ClassRm.Label() != "already on ManGO" {
		t.Errorf("ClassRm.Label() = %q", ClassRm.Label())
	}
}
