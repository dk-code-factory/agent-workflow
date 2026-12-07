//go:build !linux

package containerapi

import "context"

func (r *podmanRuntime) probeIdentity(context.Context) (string, bool, error) {
	return "", false, nil
}
