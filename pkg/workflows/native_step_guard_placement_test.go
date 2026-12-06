package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Count real iteration fences and completed-action observations. The wrapper
// delegates admission/persistence/fencing to SQLite and never approves evidence.
type nativeStepGuardStore struct {
	*SQLiteStore
	checks   atomic.Int32
	onRecord func(context.Context, Attempt) error
}

func (s *nativeStepGuardStore) CheckIteration(ctx context.Context) error {
	s.checks.Add(1)
	return s.SQLiteStore.CheckIteration(ctx)
}

func (s *nativeStepGuardStore) RecordAttempt(ctx context.Context, a Attempt) error {
	if err := s.SQLiteStore.RecordAttempt(ctx, a); err != nil {
		return err
	}
	if s.onRecord != nil {
		return s.onRecord(ctx, a)
	}
	return nil
}

type nativeStepGuardFixture struct {
	e                        *Executor
	store                    *nativeStepGuardStore
	ctx                      context.Context
	ec                       expressionContext
	step                     Step
	bindings, checkpoints    atomic.Int32
	prefixCalls, nativeCalls atomic.Int32
	stale                    atomic.Bool
	run                      func(AgentRequest) (map[string]any, error)
}

func newNativeStepGuardFixture(t *testing.T) *nativeStepGuardFixture {
	t.Helper()
	f := &nativeStepGuardFixture{}
	f.run = func(AgentRequest) (map[string]any, error) { return map[string]any{"text": "done"}, nil }
	source := actionSource + `  native:
    steps:
      - id: native
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: work}
`
	e, base := durableExecutor(t, source, agentFunc(func(_ context.Context, req AgentRequest) (map[string]any, error) {
		f.nativeCalls.Add(1)
		return f.run(req)
	}))
	f.e, f.store = e, &nativeStepGuardStore{SQLiteStore: base}
	e.Store = f.store
	spec := readSpec(&f.prefixCalls)
	bindings, validate := spec.Bindings, spec.ValidateCheckpoint
	spec.Bindings = func(ctx context.Context, ac ActionContext, in actionInput) (json.RawMessage, error) {
		f.bindings.Add(1)
		return bindings(ctx, ac, in)
	}
	spec.ValidateCheckpoint = func(ctx context.Context, ac ActionContext, cp ActionCheckpoint[actionInput, actionOutput]) error {
		f.checkpoints.Add(1)
		if f.stale.Load() {
			return errors.New("completed prefix evidence changed")
		}
		return validate(ctx, ac, cp)
	}
	registerTestAction(t, e, spec)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	owner, err := e.Prepare(ctx, RunRequest{Ref: "workflows/main.yml"})
	if err != nil {
		t.Fatal(err)
	}
	owner.Status = RunStatusRunning
	if err = base.Claim(ctx, owner, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	f.ctx = fenceContext(ctx, owner)
	all, err := e.Load("workflows/main.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.configureActions(all); err != nil {
		t.Fatal(err)
	}
	f.ec = expressionContext{RunID: owner.ID, JobID: "capture", IterationNumber: 1,
		Metadata: map[string]any{"origin_run_id": owner.ID}}
	if result, err := e.executeApplicationAction(f.ctx, all["workflows/main.yml"].Jobs["capture"].Steps[0], f.ec); err != nil || result.Status != RunStatusSucceeded {
		t.Fatal("real prefix action did not complete", result, err)
	}
	f.step = all["workflows/main.yml"].Jobs["native"].Steps[0]
	f.ec.JobID, f.ec.Ordered = "native", true
	a, reused, err := base.Begin(f.ctx, owner.ID, "native", f.step.ID, 1, false)
	if err != nil || reused {
		t.Fatal("native attempt admission failed", reused, err)
	}
	f.ec.Attempt = &a
	f.reset()
	return f
}

func (f *nativeStepGuardFixture) reset() {
	f.store.checks.Store(0)
	f.bindings.Store(0)
	f.checkpoints.Store(0)
}

func (f *nativeStepGuardFixture) execute() (map[string]any, error) {
	return f.e.executeStep(invocationContext(f.ctx, f.e.Store, f.ec.Attempt), f.step, f.ec, f.e.Slots)
}

func (f *nativeStepGuardFixture) assertCounts(t *testing.T, scans, native int32) {
	t.Helper()
	if f.store.checks.Load() != scans || f.bindings.Load() != scans || f.checkpoints.Load() != scans || f.nativeCalls.Load() != native || f.prefixCalls.Load() != 1 {
		t.Fatalf("fence/bindings/checkpoints/native/prefix = %d/%d/%d/%d/%d; want %d/%d/%d/%d/1",
			f.store.checks.Load(), f.bindings.Load(), f.checkpoints.Load(), f.nativeCalls.Load(), f.prefixCalls.Load(), scans, scans, scans, native)
	}
}

func nativeStepGuardOutput() map[string]any {
	return map[string]any{"format": "json", "repair-attempts": 1,
		"schema": map[string]any{"type": "object", "required": []any{"ok"}, "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}}}
}

func TestNativeStepGuardOneImminentScanAndNoProviderReplay(t *testing.T) {
	f := newNativeStepGuardFixture(t)
	f.run = func(AgentRequest) (map[string]any, error) {
		if f.store.checks.Load() != 1 || f.checkpoints.Load() != 1 {
			return nil, fmt.Errorf("native turn did not follow one fresh prefix scan")
		}
		return map[string]any{"text": "done"}, nil
	}
	if out, err := f.execute(); err != nil || out["text"] != "done" {
		t.Fatal(out, err)
	}
	f.assertCounts(t, 1, 1)
	// The same durable dispatch is readable without repeating its provider turn.
	f.reset()
	if out, err := f.execute(); err != nil || out["text"] != "done" {
		t.Fatal("retained native dispatch replay failed", out, err)
	}
	f.assertCounts(t, 1, 1)
}

func TestNativeStepGuardRetainedSchemaStillChecksFreshEvidence(t *testing.T) {
	for _, phase := range []string{"task_completed", "repair_completed"} {
		for _, stale := range []bool{false, true} {
			t.Run(fmt.Sprint(phase, "/stale=", stale), func(t *testing.T) {
				f := newNativeStepGuardFixture(t)
				f.step.With["output"] = nativeStepGuardOutput()
				f.run = func(req AgentRequest) (map[string]any, error) {
					if phase == "repair_completed" && !req.RepairOnly {
						return map[string]any{"text": `{"ok":"invalid"}`}, nil
					}
					return map[string]any{"text": `{"ok":true}`}, nil
				}
				if _, err := f.execute(); err != nil {
					t.Fatal("original task did not durably produce schema output", err)
				}
				rows, err := f.store.Attempts(f.ctx, f.ec.RunID)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.ID == f.ec.Attempt.ID {
						copy := row
						f.ec.Attempt = &copy
					}
				}
				if f.ec.Attempt.Phase != phase {
					t.Fatal("not the actual retained phase", f.ec.Attempt.Phase)
				}
				f.reset()
				f.nativeCalls.Store(0)
				f.stale.Store(stale)
				out, err := f.execute()
				if stale {
					if !errors.Is(err, ErrActionIntegrity) || out != nil {
						t.Fatal("stale retained output was reused", out, err)
					}
				} else if err != nil || out["structured"].(map[string]any)["ok"] != true {
					t.Fatal(out, err)
				}
				f.assertCounts(t, 1, 0)
			})
		}
	}
}

func TestNativeStepGuardStalePrefixBlocksInitialNativeCall(t *testing.T) {
	f := newNativeStepGuardFixture(t)
	f.stale.Store(true)
	if _, err := f.execute(); !errors.Is(err, ErrActionIntegrity) {
		t.Fatal("stale prefix admitted the initial native turn", err)
	}
	f.assertCounts(t, 1, 0)
}

func TestNativeStepGuardRetainedRepairAdmissionDoesNotReplayTask(t *testing.T) {
	f := newNativeStepGuardFixture(t)
	f.step.With["output"] = nativeStepGuardOutput()
	f.run = func(req AgentRequest) (map[string]any, error) {
		if req.RepairOnly {
			return nil, errors.New("fixture lost repair result")
		}
		return map[string]any{"text": `{"ok":"invalid"}`}, nil
	}
	if _, err := f.execute(); err == nil || f.ec.Attempt.Phase != "repair_admitted" {
		t.Fatal("missing retained interrupted repair", err, f.ec.Attempt.Phase)
	}
	f.reset()
	f.nativeCalls.Store(0)
	f.run = func(req AgentRequest) (map[string]any, error) {
		if !req.RepairOnly {
			return nil, errors.New("retained repair replayed original task")
		}
		if f.store.checks.Load() != 2 || f.checkpoints.Load() != 2 {
			return nil, errors.New("retained output or fresh repair admission lacked evidence check")
		}
		return map[string]any{"text": `{"ok":true}`}, nil
	}
	if out, err := f.execute(); err != nil || out["schema_repair_count"] != 2 {
		t.Fatal("original repair did not recover", out, err)
	}
	f.assertCounts(t, 2, 1)
}

func TestNativeStepGuardRepairChecksAfterDurableAdmission(t *testing.T) {
	for _, staleAfterWrite := range []bool{false, true} {
		t.Run(fmt.Sprint(staleAfterWrite), func(t *testing.T) {
			f := newNativeStepGuardFixture(t)
			f.step.With["output"] = nativeStepGuardOutput()
			var recorded atomic.Bool
			f.store.onRecord = func(ctx context.Context, a Attempt) error {
				if a.Phase != "repair_admitted" {
					return nil
				}
				rows, err := f.store.Attempts(ctx, a.RunID)
				if err != nil {
					return err
				}
				for _, row := range rows {
					if row.ID == a.ID && row.Phase == "repair_admitted" && row.RepairCount == 1 {
						recorded.Store(true)
					}
				}
				f.stale.Store(staleAfterWrite)
				return nil
			}
			f.run = func(req AgentRequest) (map[string]any, error) {
				if !req.RepairOnly {
					return map[string]any{"text": `{"ok":"invalid"}`}, nil
				}
				if !recorded.Load() || f.store.checks.Load() != 2 || f.checkpoints.Load() != 2 {
					return nil, errors.New("repair crossed its persisted/fresh-evidence boundary")
				}
				return map[string]any{"text": `{"ok":true}`}, nil
			}
			out, err := f.execute()
			if !recorded.Load() {
				t.Fatal("repair admission was not durably observed")
			}
			if staleAfterWrite {
				if !errors.Is(err, ErrActionIntegrity) {
					t.Fatal("post-admission stale evidence launched repair", out, err)
				}
				f.assertCounts(t, 2, 1)
			} else {
				if err != nil || out["schema_repair_count"] != 1 {
					t.Fatal(out, err)
				}
				f.assertCounts(t, 2, 2)
			}
		})
	}
}

func TestNativeStepGuardPreparationFailureRetainsIntegrityPrecedence(t *testing.T) {
	for _, failure := range []string{"runner", "render", "prompt", "contract", "pattern", "secret", "turns"} {
		for _, stale := range []bool{false, true} {
			t.Run(fmt.Sprint(failure, "/stale=", stale), func(t *testing.T) {
				f := newNativeStepGuardFixture(t)
				switch failure {
				case "runner":
					f.e.Agents = nil
				case "render":
					f.step.With["prompt"] = "${{ missing( }}"
				case "prompt":
					f.step.With["prompt"] = ""
				case "contract":
					f.step.With["output"] = 5
				case "pattern":
					f.step.With["output"] = map[string]any{"format": "json", "schema": map[string]any{"type": "string", "pattern": "["}}
				case "secret":
					f.ec.Secrets = map[string]string{"token": "private-fixture-secret"}
					f.step.With["output"] = map[string]any{"format": "json", "schema": map[string]any{"type": "string", "description": "private-fixture-secret"}}
				case "turns":
					f.step.With["turns"] = 0
				}
				f.stale.Store(stale)
				if _, err := f.execute(); err == nil || errors.Is(err, ErrActionIntegrity) != stale {
					t.Fatal("preparation refusal lost original error or stale-prefix precedence", err)
				}
				f.assertCounts(t, 1, 0)
			})
		}
	}
}

func TestNativeStepGuardCommandPrecedenceKeepsEntryCheck(t *testing.T) {
	f := newNativeStepGuardFixture(t)
	f.step.Argv = []string{"fixture-command"} // Takes precedence over Uses.
	var commands atomic.Int32
	f.e.Boundary = &scriptedCommandBoundary{run: func(context.Context, CommandRequest) (map[string]any, error) {
		commands.Add(1)
		return map[string]any{"stdout": "done"}, nil
	}}
	f.stale.Store(true)
	if _, err := f.execute(); !errors.Is(err, ErrActionIntegrity) || commands.Load() != 0 {
		t.Fatal("command bypassed its ordered entry guard", err, commands.Load())
	}
	f.assertCounts(t, 1, 0)
}

func TestNativeStepGuardCanceledCallerHasNoEffect(t *testing.T) {
	for _, duringGuard := range []bool{false, true} {
		t.Run(fmt.Sprint(duringGuard), func(t *testing.T) {
			f := newNativeStepGuardFixture(t)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			f.ctx = ctx
			if duringGuard {
				var ready atomic.Int32
				f.e.Ready = func(context.Context) error {
					if ready.Add(1) == 2 { // entry Ready, then imminent family Ready
						cancel()
						return ctx.Err()
					}
					return nil
				}
			} else {
				cancel()
			}
			if _, err := f.execute(); !errors.Is(err, context.Canceled) || errors.Is(err, ErrActionIntegrity) {
				t.Fatal("cancellation was lost or reported as evidence drift", err)
			}
			if f.nativeCalls.Load() != 0 || f.prefixCalls.Load() != 1 || f.bindings.Load() != 0 || f.checkpoints.Load() != 0 {
				t.Fatal("canceled boundary dispatched or replayed an effect")
			}
		})
	}
}

func TestNativeStepGuardStaleCurrentOwnerCannotDispatch(t *testing.T) {
	f := newNativeStepGuardFixture(t)
	if _, err := f.store.db.ExecContext(f.ctx, "UPDATE runs SET owner=? WHERE id=?", "replacement-owner", f.ec.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.execute(); !errors.Is(err, ErrActionIntegrity) || !strings.Contains(err.Error(), "ownership changed") || f.nativeCalls.Load() != 0 {
		t.Fatal("superseded owner dispatched a native task", err)
	}
}
