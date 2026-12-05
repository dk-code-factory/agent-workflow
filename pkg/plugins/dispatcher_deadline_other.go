//go:build !linux

package plugins

import "fmt"

func dispatcherMonotonicNS() (int64, error) {
	return 0, fmt.Errorf("caller deadline propagation currently requires Linux CLOCK_MONOTONIC")
}
