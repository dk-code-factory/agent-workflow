//go:build !linux

package process

import "fmt"

func CheckCapturedSourceMount() error {
	return fmt.Errorf("captured source kernel mount verification requires Linux")
}
