package controller

import (
	"context"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"testing"
	"time"
)

func TestDispatcherInstalledWorkflowStatusWait(t *testing.T) {
	server, client, _, workflow, _, ctx := admittedIdentityCapture(t, 10*time.Second)
	pure, err := plugins.InspectDispatchPlanPure(ctx, workflow.BoundIntent())
	if err != nil || !pure.Bound {
		t.Fatal(pure, err)
	}
	workflow.ExpectedPureIdentity = pure.Identity
	plan, _, _, err := server.captureDispatcherPlan(ctx, workflow.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	workflow.ExpectedIdentity = plan.Identity
	var root workflows.DispatchProjection
	if err = client.CallDispatcher(ctx, "POST", "/dispatcher/start-workflow", workflow, &root, workflow.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, root.RunID, workflows.RunStatusSucceeded)
	read := plugins.DispatchWorkflowRead{Workflow: workflow, RunID: root.RunID}
	<-ctx.Done() // Completed evidence is readable after the retained execution budget expires.
	var result workflows.DispatchWorkflowStatus
	// Ordinary bounded observation has no explicit CLI original-end marker.
	fresh, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err = client.callDispatcherStatusWait(fresh, "/dispatcher/wait-workflow-status", read, &result, workflow.Intent.Scope); err != nil || !result.Terminal || !result.Succeeded || result.Workflow.RunID != root.RunID {
		t.Fatal(result, err)
	}
	// Historical absence of an end selects the original immediate operation.
	if err = client.callDispatcherStatusWait(t.Context(), "/dispatcher/wait-workflow-status", read, &result, workflow.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	if err = client.Call(fresh, "POST", "/dispatcher/wait-workflow-status", read, &result); err == nil {
		t.Fatal("wait accepted caller-controlled absent carrier")
	}
}
