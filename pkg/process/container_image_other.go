//go:build !linux

package process

import (
	"context"
	"fmt"
	"os/exec"
)

func containerWorkloadCommand(ctx context.Context, argv []string) (*exec.Cmd, func(), []int, error) {
	if len(argv) == 0 || argv[0] == "__managed_image_v1" {
		return nil, func() {}, nil, fmt.Errorf("managed container images require Linux")
	}
	return exec.CommandContext(ctx, argv[0], argv[1:]...), func() {}, nil, nil
}
