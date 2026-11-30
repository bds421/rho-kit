//go:build !unix

package localbackend

import "os"

// fileID is unknown where the platform's file info has no inode; the
// version is then named by size and modification time alone.
func fileID(os.FileInfo) (dev, ino uint64, ok bool) { return 0, 0, false }
