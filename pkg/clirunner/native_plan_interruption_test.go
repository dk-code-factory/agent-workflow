package clirunner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// The actual runner prepares and checks every captured envelope; this adapter
// only ends the context after preparation, at the first physical comparison.
type interruptActualPlanRunner struct {
	*Runner
	before func(context.Context)
	checks int
}

func (r *interruptActualPlanRunner) PrepareNativePlanVerification(ctx context.Context, c *workflows.NativePlanCapture, raw json.RawMessage, origin string) (workflows.NativePlanVerifier, error) {
	prepared, err := r.Runner.PrepareNativePlanVerification(ctx, c, raw, origin)
	if err != nil {
		return nil, err
	}
	return workflows.NativePlanVerifierFunc(func(ctx context.Context, c *workflows.NativePlanCapture, raw json.RawMessage, run workflows.Run, snap workflows.Snapshot) error {
		r.checks++
		if r.before != nil {
			r.before(ctx)
		}
		return prepared.VerifyNativePlan(ctx, c, raw, run, snap)
	}), nil
}

func TestNativeExecutionActualRetainedFamilyPreservesInterruption(t *testing.T) {
	requireRecordedBoundEngine(t)
	for _, kind := range []string{"cancel", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				family := actualEnvelopeFamilyFixture(t, 2, 1024)
				probe := &interruptActualPlanRunner{Runner: family.runner}
				family.executor.Agents = probe
				if err := family.executor.VerifyNativePlan(t.Context(), family.members[1].run.ID); err != nil {
					t.Fatal("fresh verification", err)
				}
				if probe.checks != len(family.members) {
					t.Fatal("did not verify entire actual family", probe.checks)
				}
				probe.checks = 0
				var ctx context.Context
				var interrupt context.CancelFunc
				if kind == "deadline" {
					ctx, interrupt = context.WithTimeout(t.Context(), time.Second)
				} else {
					ctx, interrupt = context.WithCancel(t.Context())
				}
				defer interrupt()
				probe.before = func(ctx context.Context) {
					if kind == "deadline" {
						<-ctx.Done()
					} else {
						interrupt()
					}
				}
				err := family.executor.VerifyNativePlan(ctx, family.members[1].run.ID)
				want := context.Canceled
				class := "canceled"
				if kind == "deadline" {
					want = context.DeadlineExceeded
					class = "timeout"
				}
				if probe.checks != 1 || !errors.Is(err, want) || !contextfailure.InterruptionOnly(err) || workflows.FailureClass(err) != class {
					t.Fatal("actual verifier lost interruption", probe.checks, err, workflows.FailureClass(err))
				}
				// A returned interrupted context must not clear an independently observed
				// current-role mismatch in that same prepared verifier.
				prepared, err := family.runner.PrepareNativePlanVerification(t.Context(), family.bound.Capture, family.bound.Engine, family.members[0].run.ID)
				if err != nil {
					t.Fatal(err)
				}
				member := family.members[1]
				member.snap.Roles = json.RawMessage(`{"changed":"PRIVATE_ROLE_CANARY"}`)
				err = prepared.VerifyNativePlan(ctx, family.bound.Capture, family.bound.Engine, member.run, member.snap)
				if err == nil || err.Error() != "invalid_native_plan_verification" || contextfailure.InterruptionOnly(err) || strings.Contains(err.Error(), "PRIVATE_ROLE_CANARY") {
					t.Fatal("role drift was cleared or leaked", err)
				}
				probe.before = nil
				if err := family.executor.VerifyNativePlan(t.Context(), family.members[1].run.ID); err != nil {
					t.Fatal("fresh retry", err)
				}
				for _, member := range family.members {
					run, _, err := family.store.Load(t.Context(), member.run.ID)
					if err != nil || run.Status != workflows.RunStatusQueued || len(run.Jobs) != 0 {
						t.Fatal("pure verification activated the family", run, err)
					}
				}
			})
		})
	}
}
