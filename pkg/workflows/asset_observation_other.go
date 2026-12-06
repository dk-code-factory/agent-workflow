//go:build !linux && !openbsd && !dragonfly && !darwin && !freebsd && !netbsd

package workflows

import "os"

// Unsupported metadata never permits the owned-byte shortcut. The caller keeps
// the original complete verification followed by an independent content digest.
func assetObservationChangeTime(os.FileInfo) (int64, int64, bool) { return 0, 0, false }
