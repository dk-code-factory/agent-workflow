//go:build !linux && !darwin

package runtimeexec

import (
	"fmt"
	"os"
)

func capturedSourceOwner(os.FileInfo) (uint32, uint32, error) {
	return 0, 0, fmt.Errorf("captured source directory ownership unsupported")
}
