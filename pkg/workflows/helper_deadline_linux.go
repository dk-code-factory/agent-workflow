//go:build linux

package workflows

import "golang.org/x/sys/unix"

func helperMonotonicNS() (int64, error) {
	var tick unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &tick); err != nil {
		return 0, err
	}
	return tick.Nano(), nil
}
