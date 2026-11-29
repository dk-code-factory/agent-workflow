//go:build linux

package clirunner

import (
	"context"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

func managedContainerRejectionAfterWait(ctx, parent context.Context, owner containerapi.Owner, identity *ManagedCodexBuildIdentity, stderr *boundedBuffer, exitCode int) error {
	if context.Cause(ctx) != nil || context.Cause(parent) != nil || exitCode != 125 || len(owner.ID) != 64 || strings.Trim(owner.ID, "0123456789abcdef") != "" || owner.Name == "" || owner.Identity == "" || identity == nil || stderr.overflow {
		return nil
	}
	return process.ManagedContainerImageRejection(stderr.Bytes(), owner.Labels["agent-workflow.token"], identity.BinarySHA256, identity.BinaryBytes)
}
