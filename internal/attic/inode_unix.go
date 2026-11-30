//go:build unix

package attic

import (
	"os"
	"syscall"
)

// inodeOf returns the inode number of a FileInfo on unix (darwin + linux, the
// only platforms the attic flow runs on: the data machines are linux, the
// maintainer builds on darwin). The second result is false if the underlying
// stat is not available.
func inodeOf(fi os.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Ino), true
}
