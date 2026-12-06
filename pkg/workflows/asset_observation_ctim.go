//go:build linux || openbsd || dragonfly

package workflows

import (
	"os"
	"syscall"
)

// A content writer can restore mtime, but cannot restore the inode change time.
// Unknown file-info implementations must use the independent digest reread.
func assetObservationChangeTime(info os.FileInfo) (int64, int64, bool) {
	if info == nil {
		return 0, 0, false
	}
	s, ok := info.Sys().(*syscall.Stat_t)
	if !ok || s == nil {
		return 0, 0, false
	}
	return int64(s.Ctim.Sec), int64(s.Ctim.Nsec), true
}
