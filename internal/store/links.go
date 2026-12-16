package store

import (
	"io/fs"
	"syscall"
)

// links gives the hardlink count of a file. The store needs one filesystem for store/ and projects/ (docs/design.md,
// section 10.2), which means Linux or another Unix.
func links(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink) //nolint:unconvert // Nlink is uint32 on some systems.
	}
	return 1
}
