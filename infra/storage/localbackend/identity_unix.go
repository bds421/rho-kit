//go:build unix

package localbackend

import (
	"os"
	"syscall"
)

// fileID is the file's device and inode: an atomic Put renames a new file
// into place, so a replacement has another inode even at the same size and
// modification time.
func fileID(info os.FileInfo) (dev, ino uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), st.Ino, true //nolint:gosec,unconvert // Dev is signed on some platforms; only its bits are used
}
