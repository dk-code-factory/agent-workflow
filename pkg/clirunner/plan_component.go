package clirunner

import (
	"context"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// InspectComponentControls admits only effective controls of one captured
// component. It deliberately provides no legacy plan/execution identity and
// does not validate the task's message, payload, claim or workflow readiness.
func InspectComponentControls(ctx context.Context, request PlanAdmissionRequest, component workflows.NativeComponentSelection) PlanAdmissionReport {
	report := inspectPlanSelectionComponent(ctx, request, buildinfo.Metadata(), false, &component)
	report.Identity = ""
	report.Kind = "native-component-controls-v1"
	report.SelectionBinding = "captured-component-controls-only"
	return report
}
