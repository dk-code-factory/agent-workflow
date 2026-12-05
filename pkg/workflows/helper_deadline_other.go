//go:build !linux

package workflows

import "fmt"

func helperMonotonicNS() (int64, error) {
	return 0, fmt.Errorf("helper caller deadline requires Linux CLOCK_MONOTONIC")
}
