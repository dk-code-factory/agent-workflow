//go:build darwin || freebsd || netbsd

package workflows

import (
	"os"
	"syscall"
)

func assetObservationChangeTime(info os.FileInfo) (int64, int64, bool) {
	if info == nil {
		return 0, 0, false
	}
	s, ok := info.Sys().(*syscall.Stat_t)
	if !ok || s == nil {
		return 0, 0, false
	}
	return int64(s.Ctimespec.Sec), int64(s.Ctimespec.Nsec), true
}
