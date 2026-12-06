//go:build linux || darwin

package runtimeexec

import (
	"fmt"
	"os"
	"syscall"
)

func capturedSourceOwner(info os.FileInfo) (uint32, uint32, error) {
	value, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("captured source owner unavailable")
	}
	return value.Uid, value.Gid, nil
}
