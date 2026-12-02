package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// End a real context at a selected producer check, without wall-time races.
type nativePlanEndingContext struct {
	context.Context
	checks, at int
	end        func()
}

func (c *nativePlanEndingContext) Err() error {
	c.checks++
	if c.checks == c.at {
		c.end()
	}
	return c.Context.Err()
}

func nativePlanInterruptionContext(t *testing.T, kind string, at int) (*nativePlanEndingContext, error) {
	t.Helper()
	if kind == "deadline" {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		t.Cleanup(cancel)
		return &nativePlanEndingContext{Context: ctx, at: at, end: func() { <-ctx.Done() }}, context.DeadlineExceeded
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &nativePlanEndingContext{Context: ctx, at: at, end: cancel}, context.Canceled
}

// Exercise the real closure validators and action checkpoint recovery wrapper.
// Only the validator's traversal context differs; there is no graph dispatch.
func TestNativePlanInlineSchemaInterruptionThroughRecovery(t *testing.T) {
	for _, family := range []string{"command", "action-v1-input", "action-v1-output"} {
		for _, kind := range []string{"cancel", "deadline"} {
			t.Run(family+"/"+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					labels := make([]any, 64)
					for i := range labels {
						labels[i] = fmt.Sprintf("value-%d", i)
					}
					schema := map[string]any{"type": "object", "properties": map[string]any{"label": map[string]any{"type": "string", "enum": labels}}}
					step := map[string]any{"argv": []string{"never-dispatched"}, "with": map[string]any{"output": map[string]any{"format": "json", "schema": schema}}}
					if family != "command" {
						step = map[string]any{"uses": "docker://never-dispatched", "protocol": "action-v1", "effect": "read_only", "input-schema": schema, "output-schema": schema}
						if family == "action-v1-output" {
							step["input-schema"] = map[string]any{"type": "object"}
						}
					}
					data, err := json.Marshal(map[string]any{"jobs": map[string]any{"test": map[string]any{"steps": []any{step}}}})
					if err != nil {
						t.Fatal(err)
					}
					files := map[string][]byte{"workflows/main.yml": data}
					verify := func(ctx context.Context, validation *nativePlanValidation) error {
						_, err := nativePlanClosure(ctx, files, "workflows/main.yml", validation)
						if err != nil {
							return nativePlanVerificationError(err)
						}
						return nil
					}
					// Fresh successful closure verification establishes that the schema is valid.
					if err := verify(t.Context(), newNativePlanValidation(t.Context())); err != nil {
						t.Fatal("fresh control", err)
					}
					recovery, store := durableExecutor(t, actionSource, nil)
					var calls atomic.Int32
					spec := readSpec(&calls)
					validation := newNativePlanValidation(t.Context())
					spec.ValidateCheckpoint = func(ctx context.Context, _ ActionContext, _ ActionCheckpoint[actionInput, actionOutput]) error {
						return verify(ctx, validation)
					}
					registerTestAction(t, recovery, spec)
					run, err := recovery.Run(t.Context(), RunRequest{Ref: "workflows/main.yml"})
					if err != nil {
						t.Fatal(err)
					}
					_, snap, err := store.Load(t.Context(), run.ID)
					if err != nil {
						t.Fatal(err)
					}
					if err := recovery.configureActions(snap.Definitions); err != nil {
						t.Fatal(err)
					}
					before, err := store.ActionAttempts(t.Context(), run.ID)
					if err != nil {
						t.Fatal(err)
					}
					ctx, want := nativePlanInterruptionContext(t, kind, 16)
					validation = newNativePlanValidation(ctx)
					err = recovery.validateActionRecovery(t.Context(), run.ID, snap)
					if !errors.Is(err, want) || errors.Is(err, ErrActionIntegrity) || ctx.checks != 16 || validation.materialization.interruption != want {
						t.Fatal("inline schema lost producer interruption", ctx.checks, validation.materialization.interruption, err)
					}
					after, err := store.ActionAttempts(t.Context(), run.ID)
					if err != nil || actionHash(after) != actionHash(before) || calls.Load() != 1 {
						t.Fatal("pure recovery mutated or resent", calls.Load(), err)
					}
					validation = newNativePlanValidation(t.Context())
					if err := recovery.validateActionRecovery(t.Context(), run.ID, snap); err != nil {
						t.Fatal("fresh retry", err)
					}
					// Real schema/budget denials remain fixed even if their context subsequently ends.
					pattern := "(?:" + strings.Repeat("a", 256) + "){1000}"
					invalid := strings.Replace(string(data), `"enum":[`, `"pattern":`+fmt.Sprintf("%q", pattern)+`,"enum":[`, 1)
					files["workflows/main.yml"] = []byte(invalid)
					budgetCtx, endBudget := context.WithCancel(t.Context())
					_, budgetErr := nativePlanClosure(budgetCtx, files, "workflows/main.yml", newNativePlanValidation(budgetCtx))
					endBudget()
					if err := nativePlanVerificationError(budgetErr); budgetErr != errNativePlanMaterializationLimit || budgetCtx.Err() != context.Canceled || err.Error() != "invalid_retained_native_plan" {
						t.Fatal("real budget denial escaped after cancellation", budgetErr, err)
					}
				})
			})
		}
	}
}

func TestNativePlanObservedTaskDenialWinsLaterInterruption(t *testing.T) {
	for _, tail := range []bool{false, true} {
		for _, pending := range []bool{false, true} {
			for _, kind := range []string{"cancel", "deadline"} {
				t.Run(fmt.Sprintf("tail=%v/pending=%v/%s", tail, pending, kind), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						agent := "missing"
						if pending {
							agent = "reviewer"
						}
						workflow := "jobs: {test: {steps: [{uses: agent/run, with: {agent: " + agent + ", prompt: Review, model: '${{ jobs.runtime.model }}'}}"
						if tail {
							workflow += ", {argv: [never-dispatched]}"
						}
						workflow += "]}}"
						w, err := Parse([]byte(workflow))
						if err != nil {
							t.Fatal(err)
						}
						files := map[string][]byte{"workflows/reviewer/agent.yaml": []byte("name: reviewer\ndescription: Review\ninstructions: Review\n")}
						materialization := newNativePlanMaterialization(t.Context())
						materialization.validation = newNativePlanValidation(t.Context())
						// With no cancellation, prove the first task has exactly the expected status.
						plan, err := nativePlanOccurrences(t.Context(), map[string]*Workflow{"workflows/main.yml": w}, files, "workflows/main.yml", nil, nil, nil, "", nil, materialization, true)
						if err != nil || len(plan.Tasks) != 1 || plan.Tasks[0].Pending != pending || (!pending && plan.Tasks[0].Reason != "missing_definition") {
							t.Fatal("incorrect observed task fixture", plan, err)
						}
						ctx, want := nativePlanInterruptionContext(t, kind, 3)
						// Checks1/2 enter the call and first step; check3 is the next step or final check.
						materialization = newNativePlanMaterialization(t.Context())
						materialization.validation = newNativePlanValidation(t.Context())
						_, err = nativePlanOccurrences(ctx, map[string]*Workflow{"workflows/main.yml": w}, files, "workflows/main.yml", nil, nil, nil, "", nil, materialization, true)
						err = nativePlanVerificationError(err)
						if ctx.checks != 3 {
							t.Fatal("did not interrupt after first task", ctx.checks, err)
						}
						if pending {
							if !errors.Is(err, want) {
								t.Fatal("pending unknown invented integrity", err)
							}
						} else if err == nil || err.Error() != "invalid_retained_native_plan" || errors.Is(err, want) {
							t.Fatal("observed malformed task lost priority", err)
						}
					})
				})
			}
		}
	}
}

// The same priority must reach the actual captured execution inspection, not
// merely the occurrence walker in isolation.
func TestNativePlanCapturedObservedDenialWinsFinalInterruption(t *testing.T) {
	for _, pending := range []bool{false, true} {
		for _, kind := range []string{"cancel", "deadline"} {
			t.Run(fmt.Sprintf("pending=%v/%s", pending, kind), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					agent := "missing"
					if pending {
						agent = "reviewer"
					}
					workflow := "jobs: {test: {steps: [{uses: agent/run, with: {agent: " + agent + ", prompt: Review, model: '${{ jobs.runtime.model }}'}}]}}"
					capture, err := CaptureNativePlan(t.Context(), nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\n"), NativePlanSelection{Classification: "nonsecret"})
					if err != nil {
						t.Fatal(err)
					}
					counted := &nativePlanEndingContext{Context: t.Context()}
					plan, err := capture.Inspect(counted, "workflows/main.yml")
					if err != nil || len(plan.Tasks) != 1 || plan.Tasks[0].Pending != pending || (!pending && plan.Tasks[0].Reason != "missing_definition") {
						t.Fatal("captured control", plan, err)
					}
					ctx, want := nativePlanInterruptionContext(t, kind, counted.checks+1)
					_, err = capture.PrepareSnapshotVerification(ctx, "workflows/main.yml", strings.Repeat("a", 32), false, NativePlanStructuralControls{})
					if ctx.checks != counted.checks+1 {
						t.Fatal("final inspection check not reached", ctx.checks, counted.checks, err)
					}
					if pending {
						if !errors.Is(err, want) {
							t.Fatal("unknown became integrity", err)
						}
					} else if err == nil || err.Error() != "invalid_retained_native_plan" || errors.Is(err, want) {
						t.Fatal("captured denial lost priority", err)
					}
				})
			})
		}
	}
}
