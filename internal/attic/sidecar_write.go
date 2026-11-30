package attic

import (
	"os"
	"path/filepath"
	"time"

	"codeberg.org/mfiers/mus/internal/sidecar"
)

// writeTarSidecar writes the <tar>.mus sidecar beside the manifest root,
// recording the local tar's sha/size/mtime and its iRODS path + verified
// upload state. The tar file itself lives in the work dir, but its sidecar is
// placed in root as a signpost (so the folder documents its own backup after
// the local data is removed). Returns the sidecar path.
func writeTarSidecar(m *Manifest, plan *Plan, packed *PackResult, uploadedAt time.Time, uploadedBy string) (string, error) {
	// The sidecar's data-file reference is the tar basename within root, even
	// though the tar bytes aren't kept there — the sidecar is a pointer to the
	// remote object, mirroring how mus sidecars point at uploaded files.
	sidecarDataPath := filepath.Join(plan.Root, plan.TarBasename)
	sidecarPath := sidecar.SidecarPath(sidecarDataPath)

	st, err := os.Stat(packed.TarPath)
	if err != nil {
		return "", err
	}

	doc := &sidecar.Doc{
		Version:     1,
		DataProject: plan.DataProject,
		Created:     uploadedAt,
		Updated:     uploadedAt,
		File: sidecar.FileInfo{
			Sha256: packed.TarSha256,
			Size:   packed.TarSize,
			Mtime:  st.ModTime(),
			Hashed: uploadedAt,
		},
		IRODS: &sidecar.IRODS{
			Path:       plan.RemoteTar,
			Status:     "uploaded",
			UploadedAt: uploadedAt,
			UploadedBy: uploadedBy,
			Message:    "attic backup: " + m.Archive,
		},
		ELN: &sidecar.ELN{
			ExperimentID:   plan.ELNExperiment,
			ExperimentName: plan.ELNName,
		},
	}
	if err := sidecar.Write(sidecarPath, doc); err != nil {
		return "", err
	}
	return sidecarPath, nil
}
