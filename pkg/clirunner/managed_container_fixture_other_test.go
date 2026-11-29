//go:build !linux

package clirunner

import (
	"context"
	"errors"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"os"
)

func managedContainerFixtureRunner(r *Runner) *Runner { return r }
func managedFixtureRunTurn(ctx context.Context, r *Runner, req workflows.SessionRequest, emit func(workflows.ProviderEvent)) (result workflows.SessionResult, returned error) {
	defer func() {
		returned = errors.Join(returned, captureManagedNativeTurn(ctx, r, req, result, returned))
	}()
	if os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_CONTAINER_IMAGE") != "" {
		return workflows.SessionResult{}, fmt.Errorf("managed container conformance requires Linux")
	}
	return r.RunTurn(ctx, req, emit)
}
