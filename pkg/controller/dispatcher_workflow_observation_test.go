package controller

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestDispatcherWorkflowObservationRetainsIndependentCaptureDeadlineJoin(t *testing.T) {
	for _, injury := range []string{"deadline", "owner", "admission"} {
		t.Run(injury, func(t *testing.T) {
			server, _, _, workflow, result, ctx := admittedIdentityCapture(t, 30*time.Second)
			pure, err := plugins.InspectDispatchPlanPure(ctx, workflow.BoundIntent())
			if err != nil || !pure.Bound {
				t.Fatal(pure, err)
			}
			workflow.ExpectedPureIdentity = pure.Identity
			plan, bound, source, err := server.captureDispatcherPlan(ctx, workflow.BoundIntent())
			if err != nil || !plan.Bound {
				t.Fatal(plan, err)
			}
			workflow.ExpectedIdentity = plan.Identity
			owned, cancel, err := server.identityCaptureContext(ctx, workflow.BoundIntent())
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			run, err := server.Executor.Prepare(owned, workflows.RunRequest{NativePlan: bound, Package: source, Ref: bound.Entry, RequestID: workflow.Intent.Scope.RequestID, Inputs: workflow.Intent.Inputs, SecretRefs: workflow.Intent.SecretRefs})
			if err != nil {
				t.Fatal(err)
			}
			expected, err := server.dispatcherWorkflowReadExpected(ctx, workflow.BoundIntent())
			if err != nil {
				t.Fatal(err)
			}
			if got, err := server.Executor.ReadDispatcherWorkflowStatus(context.Background(), run.ID, expected); err != nil || got == nil {
				t.Fatal(got, err)
			}
			db, err := sql.Open("sqlite", filepath.Join(server.Dir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			switch injury {
			case "deadline":
				_, err = db.Exec("UPDATE runs SET snapshot=json_remove(CAST(snapshot AS TEXT),'$.caller_deadline') WHERE id=?", result.Capture.RunID)
			case "owner":
				_, err = db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", result.Capture.RunID)
			case "admission":
				_, err = db.Exec("DELETE FROM admission_requests WHERE run_id=?", result.Capture.RunID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := server.Executor.ReadDispatcherWorkflowStatus(ctx, run.ID, expected); err == nil || got != nil {
				t.Fatal("retained root replaced independently changed capture", got, err)
			}
		})
	}
}
