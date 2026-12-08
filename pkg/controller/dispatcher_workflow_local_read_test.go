package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Retain the real configured verifier. Only the test-owned writer/error is
// inserted AFTER its full comparison, so the final SQL fence must notice it.
type localWorkflowProgressEngine struct {
	workflows.AgentRunner
	workflows.NativePlanEngine
	calls atomic.Int32
	after func(context.Context) error
}

func (v *localWorkflowProgressEngine) VerifyNativePlan(ctx context.Context, capture *workflows.NativePlanCapture, raw json.RawMessage, run workflows.Run, snapshot workflows.Snapshot) error {
	if err := v.NativePlanEngine.VerifyNativePlan(ctx, capture, raw, run, snapshot); err != nil {
		return err
	}
	if v.calls.Add(1) == 1 {
		return v.after(ctx)
	}
	return nil
}

func TestDispatcherLocalWorkflowReadReprovesOriginalClaimWithinExistingClientEnd(t *testing.T) {
	for _, mode := range []string{"historical-no-client-bound", "existing-client-bound", "hard-source-error"} {
		t.Run(mode, func(t *testing.T) {
			server, read := workflowResultController(t)
			root, _, err := server.Store.Load(t.Context(), read.RunID)
			if err != nil {
				t.Fatal(err)
			}
			// The fixture is prepared without Serve/Run. Restore its original
			// queued state, then use the REAL Claim transaction during the read.
			root.Status = workflows.RunStatusQueued
			root.FinishedAt = time.Time{}
			root.Outputs = nil
			if err := server.Store.Save(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			expected, err := server.dispatcherWorkflowReadExpected(t.Context(), read.Workflow.BoundIntent())
			if err != nil {
				t.Fatal(err)
			}
			hard := errors.New("test-owned source verifier refusal")
			writerCalls := 0
			original := server.Executor.Agents
			verifier := &localWorkflowProgressEngine{AgentRunner: original, NativePlanEngine: original.(workflows.NativePlanEngine)}
			verifier.after = func(ctx context.Context) error {
				if mode == "hard-source-error" {
					return hard
				}
				writerCalls++
				claimed := *root
				claimed.Status = workflows.RunStatusRunning
				return server.Store.Claim(ctx, &claimed, workflows.RunStatusQueued)
			}
			server.Executor.Agents = verifier
			if err := server.Executor.ConfigureNativePlanVerification(); err != nil {
				t.Fatal(err)
			}
			hardBaseline := ""
			if mode == "hard-source-error" {
				got, err := server.Executor.LookupDispatcherWorkflow(context.Background(), expected)
				if got != nil || err == nil || verifier.calls.Load() != 1 || writerCalls != 0 {
					t.Fatal("historical hard refusal differs", got, err, verifier.calls.Load(), writerCalls)
				}
				hardBaseline = err.Error()
				verifier.calls.Store(0)
			}
			client := NewClient(server.Dir)
			if mode == "historical-no-client-bound" {
				client.HTTP.Timeout = 0
			}
			ctx, cancel := client.dispatcherWorkflowReadContext(context.Background())
			defer cancel()
			originalEnd, bounded := ctx.Deadline()
			got, err := server.Executor.LookupDispatcherWorkflow(ctx, expected)
			switch mode {
			case "historical-no-client-bound":
				if bounded || got != nil || err == nil || err.Error() != "original workflow advanced during public observation" || writerCalls != 1 {
					t.Fatal("original unbounded failure not reproduced", got, err, writerCalls)
				}
			case "existing-client-bound":
				if !bounded || got == nil || got.RunID != root.ID || got.Status != workflows.RunStatusRunning || err != nil || writerCalls != 1 || verifier.calls.Load() != 2 {
					t.Fatal("lost-response lookup did not fully reprove original", got, err, writerCalls, verifier.calls.Load())
				}
				if end, _ := ctx.Deadline(); end != originalEnd {
					t.Fatal("read renewed its original end")
				}
			case "hard-source-error":
				if got != nil || err == nil || err.Error() != hardBaseline || verifier.calls.Load() != 1 || writerCalls != 0 {
					t.Fatal("hard refusal became retry or authority", got, err, verifier.calls.Load(), writerCalls)
				}
			}
			attempts, err := server.Store.Attempts(t.Context(), root.ID)
			if err != nil || len(attempts) != 0 {
				t.Fatal("read executed a task", attempts, err)
			}
		})
	}
}

func TestDispatcherLocalWorkflowReadContextNeverExtendsCallerOrAddsMissingAllowance(t *testing.T) {
	client := &Client{HTTP: &http.Client{Timeout: 30 * time.Second}}
	entered := time.Now()
	ctx, cancel := client.dispatcherWorkflowReadContext(context.Background())
	end, bounded := ctx.Deadline()
	if !bounded || end.Before(entered) || end.After(time.Now().Add(client.HTTP.Timeout)) {
		t.Fatal("existing client bound differs", end)
	}
	cancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal(ctx.Err())
	}
	parentEnd := time.Now().Add(time.Second)
	parent, parentCancel := context.WithDeadline(context.Background(), parentEnd)
	defer parentCancel()
	ctx, cancel = client.dispatcherWorkflowReadContext(parent)
	defer cancel()
	if got, _ := ctx.Deadline(); got != parentEnd {
		t.Fatal("earlier original end changed", got, parentEnd)
	}
	parentCancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("cancellation lost", ctx.Err())
	}
	expired, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	ctx, cancel = client.dispatcherWorkflowReadContext(expired)
	defer cancel()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("expired original revived", ctx.Err())
	}
	client.HTTP.Timeout = 0
	ctx, cancel = client.dispatcherWorkflowReadContext(context.Background())
	defer cancel()
	if _, bounded := ctx.Deadline(); bounded {
		t.Fatal("missing original allowance manufactured")
	}
}

func TestDispatcherLocalWorkflowOperationsRetainExpiredAndHardScopeRefusals(t *testing.T) {
	server, read := workflowResultController(t)
	ensures := 0
	operations := DispatcherSessionOperations(server.Dir, read.Workflow.Intent.Scope.Workspace, func(context.Context) error { ensures++; return errors.New("unexpected controller bootstrap") })
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for _, invoke := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := operations.LookupSession(ctx, read.Workflow.BoundIntent())
			return err
		},
		func(ctx context.Context) error {
			_, err := operations.WorkflowStatus(ctx, plugins.DispatchSessionRead{Session: read.Workflow.BoundIntent(), RunID: read.RunID})
			return err
		},
		func(ctx context.Context) error {
			_, err := operations.WorkflowResult(ctx, plugins.DispatchSessionRead{Session: read.Workflow.BoundIntent(), RunID: read.RunID})
			return err
		},
		func(ctx context.Context) error {
			_, err := operations.ReadGates(ctx, plugins.DispatchSessionRead{Session: read.Workflow.BoundIntent(), RunID: read.RunID})
			return err
		},
	} {
		if err := invoke(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("expired original observation changed", err)
		}
	}
	changed := read.Workflow.BoundIntent()
	changed.Intent.Scope.OriginalDigest = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	if got, err := operations.LookupSession(context.Background(), changed); got != nil || err == nil {
		t.Fatal("foreign source accepted", got, err)
	}
	if ensures != 0 {
		t.Fatal("local refusal bootstrapped controller", ensures)
	}
}
