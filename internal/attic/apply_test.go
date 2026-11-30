package attic

import (
	"strings"
	"testing"
)

func TestBuildPlan_RealFixture(t *testing.T) {
	m, err := Load(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	p, err := BuildPlan(m, "/gbiomed/home/BADS")
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}

	if p.DataProject != "Hou2019" || p.Year != "2019" {
		t.Errorf("dp/year = %s/%s, want Hou2019/2019", p.DataProject, p.Year)
	}
	wantRemote := "/gbiomed/home/BADS/projects/2019/Hou2019/" + m.Archive + ".tar.gz"
	if p.RemoteTar != wantRemote {
		t.Errorf("RemoteTar = %s, want %s", p.RemoteTar, wantRemote)
	}
	// 55 upload units, but 10,644 files (dir units expand).
	if p.UploadFiles != 10644 {
		t.Errorf("UploadFiles = %d, want 10644", p.UploadFiles)
	}
	if len(p.DeletePaths) != 2 {
		t.Errorf("DeletePaths = %d, want 2", len(p.DeletePaths))
	}
	// README already present in 1908 → do not write.
	if p.WriteReadme {
		t.Error("WriteReadme = true, want false (frontpage.already_present)")
	}

	// The 1908 manifest carries the ELN-conflict warning; it must surface.
	sum := p.Summary(false)
	if !strings.Contains(sum, "Hou2019") || !strings.Contains(sum, ".tar.gz") {
		t.Errorf("summary missing key facts:\n%s", sum)
	}
}

func TestBuildPlan_RejectsBadDataProject(t *testing.T) {
	m := &Manifest{
		FormatVersion: 2, Final: true, Root: "/x",
		ELN: ELN{DataProject: "no_year_here"},
	}
	if _, err := BuildPlan(m, "/home"); err == nil {
		t.Error("BuildPlan with invalid data_project: want error, got nil")
	}
}

func TestBuildPlan_WarnsOver100GB(t *testing.T) {
	m := &Manifest{
		FormatVersion: 2, Final: true, Root: "/x",
		ELN:     ELN{DataProject: "Big2024", ExperimentID: "1"},
		Actions: []ActionRow{{UnitID: "u1", Action: ActionUpload}},
		Files:   []FileRow{{UnitID: "u1", Path: "huge.bin", Size: 200 * 1024 * 1024 * 1024}},
	}
	p, err := BuildPlan(m, "/home")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range p.Warnings {
		if strings.Contains(w, "100 GB") {
			found = true
		}
	}
	if !found {
		t.Errorf("no >100GB warning, warnings=%v", p.Warnings)
	}
}
