// Package attic parses and executes "cleaning the attic" apply manifests.
//
// An apply manifest is produced by the attic review site (attic.fie.rs) once a
// legacy data-machine folder has been reviewed and marked Ready. It is a zip of
// a directory describing, per file, whether to back it up to ManGO (upload),
// record a pointer to an existing backup (rm), or remove it as junk (delete).
// `mus attic` fetches, verifies (check), and executes (apply) that manifest.
//
// This package owns manifest parsing + verification + the apply engine. The
// cobra wiring lives in internal/cli/attic.go. mus never BUILDS manifests —
// attic owns the format (manifest_format_version, see SupportedFormatVersion).
package attic

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SupportedFormatVersion is the single manifest_format_version this build
// understands. A manifest with any other version is refused rather than guessed
// at — the format carries removal instructions for real data.
const SupportedFormatVersion = 2

// Action is a per-unit decision from the review site.
type Action string

const (
	// ActionUpload: keep the file; it is not yet on ManGO. Back it up.
	ActionUpload Action = "upload"
	// ActionRm: the file is already on ManGO. Verify + write a pointer, then
	// the local copy may be removed.
	ActionRm Action = "rm"
	// ActionDelete: junk (lock files, editor backups). Removed locally after an
	// unchanged check; never backed up.
	ActionDelete Action = "delete"
	// ActionSkip: undecided. A manifest containing any skip unit is refused.
	ActionSkip Action = "skip"
)

// Label returns the human-facing phrase for an action, used in all user-visible
// summaries. The raw action strings ("upload"/"rm"/"delete") are the attic site's
// wire format and must not change; these labels are chosen to be unambiguous
// about what happens to the LOCAL copy, since every non-skip action ends with the
// local copy gone:
//   - upload → "back up"            (archived to ManGO + ELN first, then removed)
//   - rm     → "already on ManGO"   (a verified remote copy exists; local dropped)
//   - delete → "drop (no backup)"   (junk; thrown away with no safety net)
func (a Action) Label() string {
	switch a {
	case ActionUpload:
		return "back up"
	case ActionRm:
		return "already on ManGO"
	case ActionDelete:
		return "drop (no backup)"
	case ActionSkip:
		return "undecided"
	default:
		return string(a)
	}
}

// Manifest is the parsed manifest.json control file plus the sibling TSV tables
// (actions, files) and the bundle's own directory. Only the load-bearing fields
// are modelled; unknown JSON fields are ignored.
type Manifest struct {
	FormatVersion int    `json:"manifest_format_version"`
	Draft         bool   `json:"draft"`
	Final         bool   `json:"final"`
	Archive       string `json:"archive"`
	Host          string `json:"host"`
	Root          string `json:"root"`
	Folder        string `json:"folder"`
	Generated     string `json:"generated"`

	Reviewers          []Reviewer     `json:"reviewers"`
	Units              map[string]int `json:"units"`
	Warnings           []string       `json:"warnings"`
	Frontpage          Frontpage      `json:"frontpage"`
	ELN                ELN            `json:"eln"`
	Checksums          bool           `json:"checksums"`
	RetrievalKeySha256 string         `json:"retrieval_key_sha256"`

	// FilesSha256 maps each file IN THE BUNDLE (forward-slash relative path) to
	// its sha256, for bundle-integrity verification. Keys use "/" on every OS.
	FilesSha256 map[string]string `json:"files_sha256"`

	// Dir is the on-disk directory the manifest was loaded from (not in JSON).
	Dir string `json:"-"`
	// Actions and Files are the parsed sibling TSV tables (not in JSON).
	Actions []ActionRow `json:"-"`
	Files   []FileRow   `json:"-"`
}

// Reviewer is one entry of the manifest's reviewers list.
type Reviewer struct {
	ORCID string `json:"orcid"`
	Name  string `json:"name"`
	Ready struct {
		IsReady int    `json:"is_ready"`
		Created string `json:"created"`
	} `json:"ready"`
}

// Frontpage describes the project README the site wants left in the root.
type Frontpage struct {
	File           string `json:"file"`
	Origin         string `json:"origin"`
	ReadmeTarget   string `json:"readme_target"`
	AlreadyPresent bool   `json:"already_present"`
	NeverOverwrite bool   `json:"never_overwrite"`
}

// ELN is the single ELN experiment the whole folder's backup is reported to.
type ELN struct {
	ExperimentID   string `json:"eln_experiment_id"`
	ExperimentName string `json:"eln_experiment_name"`
	DataProject    string `json:"data_project"`
	Source         string `json:"source"`
	Folder         string `json:"folder"`
}

// ActionRow is one row of actions.tsv.
type ActionRow struct {
	UnitID            string
	Action            Action
	Path              string // relative to Root
	Kind              string // "file" | "dir"
	FileCount         int
	Bytes             int64
	DataProject       string
	ELNExperimentID   string
	ELNExperimentName string
	Message           string
	Reason            string
}

// FileRow is one row of files.tsv. Sha256 is empty for a symlink (lstat-only).
type FileRow struct {
	UnitID string
	Path   string // relative to Root
	Size   int64
	Mtime  int64
	Inode  uint64
	Sha256 string
}

// Load reads a manifest directory (the extracted bundle) from disk: manifest.json
// plus actions.tsv and files.tsv. It does NOT verify the bundle against the
// folder on disk — that is Check's job. It fails only on structural problems
// (missing files, malformed JSON/TSV, unsupported format version).
func Load(dir string) (*Manifest, error) {
	jsonPath := filepath.Join(dir, "manifest.json")
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if m.FormatVersion != SupportedFormatVersion {
		return nil, fmt.Errorf("unsupported manifest_format_version %d (this mus understands %d)", m.FormatVersion, SupportedFormatVersion)
	}
	m.Dir = dir

	actions, err := parseActions(filepath.Join(dir, "actions.tsv"))
	if err != nil {
		return nil, fmt.Errorf("parse actions.tsv: %w", err)
	}
	m.Actions = actions

	files, err := parseFiles(filepath.Join(dir, "files.tsv"))
	if err != nil {
		return nil, fmt.Errorf("parse files.tsv: %w", err)
	}
	m.Files = files

	return &m, nil
}

// actionCols is the exact column order of actions.tsv (format version 2).
var actionCols = []string{
	"unit_id", "action", "path", "kind", "file_count", "bytes",
	"data_project", "eln_experiment_id", "eln_experiment_name", "message", "reason",
}

func parseActions(path string) ([]ActionRow, error) {
	records, err := readTSV(path, actionCols)
	if err != nil {
		return nil, err
	}
	rows := make([]ActionRow, 0, len(records))
	for i, rec := range records {
		fc, err := strconv.Atoi(rec["file_count"])
		if err != nil {
			return nil, fmt.Errorf("row %d: file_count %q: %w", i+1, rec["file_count"], err)
		}
		by, err := strconv.ParseInt(rec["bytes"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("row %d: bytes %q: %w", i+1, rec["bytes"], err)
		}
		rows = append(rows, ActionRow{
			UnitID:            rec["unit_id"],
			Action:            Action(rec["action"]),
			Path:              rec["path"],
			Kind:              rec["kind"],
			FileCount:         fc,
			Bytes:             by,
			DataProject:       rec["data_project"],
			ELNExperimentID:   rec["eln_experiment_id"],
			ELNExperimentName: rec["eln_experiment_name"],
			Message:           rec["message"],
			Reason:            rec["reason"],
		})
	}
	return rows, nil
}

// filesCols is the exact column order of files.tsv (format version 2, with the
// sha256 column attic added 2026-11-26).
var filesCols = []string{"unit_id", "path", "size", "mtime", "inode", "sha256"}

func parseFiles(path string) ([]FileRow, error) {
	records, err := readTSV(path, filesCols)
	if err != nil {
		return nil, err
	}
	rows := make([]FileRow, 0, len(records))
	for i, rec := range records {
		size, err := strconv.ParseInt(rec["size"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("row %d: size %q: %w", i+1, rec["size"], err)
		}
		mtime, err := strconv.ParseInt(rec["mtime"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("row %d: mtime %q: %w", i+1, rec["mtime"], err)
		}
		inode, err := strconv.ParseUint(rec["inode"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("row %d: inode %q: %w", i+1, rec["inode"], err)
		}
		rows = append(rows, FileRow{
			UnitID: rec["unit_id"],
			Path:   rec["path"],
			Size:   size,
			Mtime:  mtime,
			Inode:  inode,
			Sha256: rec["sha256"],
		})
	}
	return rows, nil
}

// readTSV reads a tab-separated file whose header must equal wantCols exactly
// (order included), and returns one map[col]value per data row. A header that
// does not match is an error — the format is pinned, not sniffed. The sha256
// column was added to files.tsv on 2026-11-26; an old header without it fails
// here, which is the intended "re-export the bundle" signal.
func readTSV(path string, wantCols []string) ([]map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024) // tolerate long note/message cells
	if !sc.Scan() {
		return nil, fmt.Errorf("%s: empty file", filepath.Base(path))
	}
	header := strings.Split(strings.TrimRight(sc.Text(), "\n"), "\t")
	if !sameCols(header, wantCols) {
		return nil, fmt.Errorf("%s: unexpected columns %v (want %v)", filepath.Base(path), header, wantCols)
	}

	var out []map[string]string
	line := 1
	for sc.Scan() {
		line++
		text := strings.TrimRight(sc.Text(), "\n")
		if text == "" {
			continue
		}
		fields := strings.Split(text, "\t")
		if len(fields) != len(wantCols) {
			return nil, fmt.Errorf("%s line %d: %d fields, want %d", filepath.Base(path), line, len(fields), len(wantCols))
		}
		rec := make(map[string]string, len(wantCols))
		for i, col := range wantCols {
			rec[col] = fields[i]
		}
		out = append(out, rec)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func sameCols(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if strings.TrimSpace(got[i]) != want[i] {
			return false
		}
	}
	return true
}
