//go:build !unix

package attic

import "os"

// inodeOf has no inode concept on non-unix platforms; report unavailable so the
// inode check is skipped there. mus's attic flow targets unix in practice.
func inodeOf(os.FileInfo) (uint64, bool) { return 0, false }
