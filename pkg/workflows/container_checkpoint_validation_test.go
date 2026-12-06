package workflows

import (
	"context"
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"math"
	"os"
	"strings"
	"testing"
)

// Keep the historical geometry oracle independent of the new pure helper.
func originalCheckpointFrame(f executionFence, ac ActionContext, input, bindings json.RawMessage, result ActionValue, opted bool, group string, present bool) ([]byte, error) {
	var reserved *taskStateDescriptor
	if present {
		reserved = &taskStateDescriptor{Socket: taskStateMount + "/rpc.sock", Token: strings.Repeat("0", 64), Group: group}
	}
	f.id = strings.Repeat("0", max(32, len(f.id)))
	f.generation = math.MaxInt64
	var deadline *HelperCallerDeadline
	if opted {
		deadline = helperDeadlineTuple(math.MaxInt64, f, ac, "validate_checkpoint")
	}
	return encodeContainerRequestWithDeadline(f, ac, "validate_checkpoint", input, bindings, result, deadline, reserved)
}
func TestContainerCheckpointExactRecoveryGeometry(t *testing.T) {
	for _, group := range []string{"", `quoted"\group`, strings.Repeat("g", 128)} {
		for _, present := range []bool{false, true} {
			for _, opted := range []bool{false, true} {
				for _, domain := range []string{"input", "bindings", "output", "evidence", "receipt"} {
					f := executionFence{id: strings.Repeat("r", 64), generation: 1}
					ac := ActionContext{RunID: "original", JobID: "job", StepID: "step", OperationKey: "original-operation", ExecutionFingerprint: "retained-execution", CredentialRefs: `{"TOKEN":"original-reference"}`, AttemptID: "attempt", Attempt: 1, Generation: 1}
					// Always retain the complete other domains while locating one exact edge.
					frame := func(n int) (json.RawMessage, json.RawMessage, ActionValue) {
						input := json.RawMessage(`{"value":"retained-input"}`)
						bindings := json.RawMessage(`{"resource":"retained-bindings"}`)
						result := ActionValue{Output: json.RawMessage(`{"head":"retained-output"}`), Evidence: json.RawMessage(`{"digest":"retained-evidence"}`), Receipt: json.RawMessage(`{"receipt":"retained-receipt"}`)}
						large, _ := json.Marshal(map[string]string{"payload": strings.Repeat("x", n)})
						switch domain {
						case "input":
							input = large
						case "bindings":
							bindings = large
						case "output":
							result.Output = large
						case "evidence":
							result.Evidence = large
						case "receipt":
							result.Receipt = large
						}
						return input, bindings, result
					}
					input, bindings, result := frame(0)
					empty, err := originalCheckpointFrame(f, ac, input, bindings, result, opted, group, present)
					if err != nil {
						t.Fatal(err)
					}
					lo := (1 << 20) - len(empty)
					input, bindings, result = frame(lo)
					edge, err := originalCheckpointFrame(f, ac, input, bindings, result, opted, group, present)
					if err != nil || len(edge) != 1<<20 {
						t.Fatal("oracle did not reach exact original byte ceiling", len(edge), err)
					}
					accepted, refused := false, false
					for _, n := range []int{0, lo, lo + 1} {
						input, bindings, result := frame(n)
						_, want := originalCheckpointFrame(f, ac, input, bindings, result, opted, group, present)
						got := validateContainerRecoveryEnvelope(f, ac, input, bindings, result, opted, group, present)
						if (got == nil) != (want == nil) {
							t.Fatalf("domain=%s group=%d present=%v opted=%v size=%d old=%v new=%v", domain, len(group), present, opted, n, want, got)
						}
						accepted = accepted || got == nil
						refused = refused || got != nil
					}
					if !accepted || !refused {
						t.Fatal("did not exercise both byte-boundary outcomes")
					}
				}
			}
		}
	}
}

func TestContainerCheckpointProductionRegistrationAndLegacyContracts(t *testing.T) {
	e, store, d := containerExecutor(t)
	f := &protocolFixture{binding: "fixed"}
	installProtocolWorkflow(t, e, d, f, structuredWorkflow)
	run, err := e.Prepare(t.Context(), RunRequest{Ref: "workflows/test.yml"})
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.configureActions(snap.Definitions); err != nil {
		t.Fatal(err)
	}
	for _, a := range e.applicationActions {
		if a.containerCheckpoint == nil || a.recovery == nil {
			t.Fatal("production validator or pre/post recovery absent")
		}
	}
	e.Boundary = &checkpointContractBoundary{}
	if err = e.configureContainerActions(snap.Definitions); err != nil {
		t.Fatal(err)
	}
	for _, a := range e.applicationActions {
		if a.containerCheckpoint != nil || a.recovery == nil {
			t.Fatal("custom boundary contract changed")
		}
	}
}

type checkpointContractBoundary struct{ boundCommandBoundary }

func (*checkpointContractBoundary) RunContainerAction(context.Context, ContainerActionRequest) (ContainerActionResponse, error) {
	panic("registration test never executes")
}

func TestContainerCheckpointGenericRecoveryStillPrecedesValidation(t *testing.T) {
	var phases []string
	_, schema, err := actionSchema[map[string]any]()
	if err != nil {
		t.Fatal(err)
	}
	a := &registeredAction{output: schema, recovery: func(context.Context, ActionContext, json.RawMessage, json.RawMessage, ActionValue) error {
		phases = append(phases, "recovery")
		return nil
	}, validate: func(context.Context, ActionContext, json.RawMessage, json.RawMessage, ActionValue) error {
		phases = append(phases, "validate")
		return nil
	}}
	if err := a.validateResult(t.Context(), ActionAttempt{Result: ActionValue{Output: json.RawMessage(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(phases, ",") != "recovery,validate" {
		t.Fatal(phases)
	}
}

func TestContainerCheckpointFreshMetadataProofCounts(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "shared"}[shared], func(t *testing.T) {
			e, store, engine, _, req := boundExecutionFixture(t)
			probe := &helperMetadataCountingEngine{boundExecutionEngine: engine}
			e.Agents = probe
			run, err := e.Prepare(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			run.Status = RunStatusRunning
			if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
				t.Fatal(err)
			}
			ctx := fenceContext(t.Context(), run)
			ce, cs, d := containerExecutor(t)
			protocol := &protocolFixture{binding: "fixed"}
			installProtocolWorkflow(t, ce, d, protocol, structuredWorkflow)
			cr, err := ce.Prepare(t.Context(), RunRequest{Ref: "workflows/test.yml"})
			if err != nil {
				t.Fatal(err)
			}
			_, snap, err := cs.Load(t.Context(), cr.ID)
			if err != nil {
				t.Fatal(err)
			}
			job := snap.Definitions["workflows/test.yml"].Jobs["capture"]
			step := job.Steps[0]
			p := job.Container.Implementation
			e.Boundary = nil
			e.ContainerGuardianDirectory = ce.ContainerGuardianDirectory
			e.Slots = ce.Slots
			if shared {
				scope := &jobContainerScope{implementation: p, slots: e.Slots, executor: e}
				ctx = context.WithValue(ctx, jobContainerKey{}, scope)
				t.Cleanup(func() {
					if err := scope.close(ctx); err != nil {
						t.Error(err)
					}
				})
			}
			ac := ActionContext{RunID: run.ID, Generation: run.Generation, JobID: "capture", StepID: "current", OperationKey: "fixed", AttemptID: randomID(), Attempt: 1}
			r := ActionAttempt{Context: ac, Input: json.RawMessage(`{"value":"ready"}`), Bindings: json.RawMessage(`{"resource":"fixed"}`), Result: ActionValue{Output: json.RawMessage(`{"head":"ready"}`)}}
			// Warm the shared service exactly as bindings does, then compare both
			// validation routes under the same current bound source/store.
			if _, err = e.containerHook(ctx, step, p, ac, "bindings", r.Input, nil, ActionValue{}); err != nil {
				t.Fatal("bindings", err)
			}
			probe.count = 0
			// Shared checkpoint hooks now own their independent recovery check.
			// Standalone legacy callers still perform the separate check.
			if !shared {
				if err = e.validateContainerRecoveryRequest(ctx, ac, r.Input, r.Bindings, r.Result); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = e.containerHook(ctx, step, p, ac, "validate_checkpoint", r.Input, r.Bindings, r.Result); err != nil {
				t.Fatal("legacy", err)
			}
			before := probe.count
			probe.count = 0
			v := containerCheckpointValidator{executor: e, step: step, implementation: p}
			if err = v.validate(ctx, r); err != nil {
				t.Fatal("integrated", err)
			}
			wantBefore, wantAfter := 2, 1
			if shared {
				wantBefore, wantAfter = 2, 2
			}
			if before != wantBefore || probe.count != wantAfter {
				t.Fatalf("full family callback counts before=%d after=%d want=%d/%d", before, probe.count, wantBefore, wantAfter)
			}
			t.Logf("validation family callback counts old=%d new=%d (bindings separate)", before, probe.count)
			probe.denied = true
			if err = v.validate(ctx, r); err == nil {
				t.Fatal("changed source/policy accepted")
			}
			probe.denied = false
			if !shared {
				if _, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID); err != nil {
					t.Fatal(err)
				}
				if err = v.validate(ctx, r); err == nil {
					t.Fatal("stale execution generation accepted")
				}
				if _, err = store.db.Exec("UPDATE runs SET generation=generation-1 WHERE id=?", run.ID); err != nil {
					t.Fatal(err)
				}
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if err = v.validate(cancelled, r); err == nil {
				t.Fatal("cancelled validation accepted")
			}
			if _, err = store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", []byte("{"), run.ID); err != nil {
				t.Fatal(err)
			}
			if err = v.validate(ctx, r); err == nil {
				t.Fatal("corrupt current checkpoint accepted")
			}

		})
	}
}

func TestContainerCheckpointReusedIdentityEndpointKeepsRecoveryProof(t *testing.T) {
	service, _, run, ctx, ac := currentRunFixture(t)
	e := service.executor
	engine := e.Agents.(*envelopeExecutionEngine)

	ce, cs, d := containerExecutor(t)
	protocol := &protocolFixture{binding: "fixed"}
	installProtocolWorkflow(t, ce, d, protocol, structuredWorkflow)
	cr, err := ce.Prepare(t.Context(), RunRequest{Ref: "workflows/test.yml"})
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := cs.Load(t.Context(), cr.ID)
	if err != nil {
		t.Fatal(err)
	}
	job := snap.Definitions["workflows/test.yml"].Jobs["capture"]
	e.ContainerGuardianDirectory = ce.ContainerGuardianDirectory
	e.Slots = ce.Slots
	scope := &jobContainerScope{implementation: job.Container.Implementation, slots: e.Slots, executor: e, taskState: service}
	ctx = context.WithValue(ctx, jobContainerKey{}, scope)
	ac.OperationKey = "fixed"
	ac.Generation = run.Generation
	r := ActionAttempt{Context: ac, Input: json.RawMessage(`{"value":"ready"}`), Bindings: json.RawMessage(`{"resource":"fixed"}`), Result: ActionValue{Output: json.RawMessage(`{"head":"ready"}`)}}
	v := containerCheckpointValidator{executor: e, step: job.Steps[0], implementation: job.Container.Implementation}
	if err = v.validate(ctx, r); err != nil {
		t.Fatal(err)
	}

	engine.denied = true
	if err = v.validate(ctx, r); err == nil {
		t.Fatal("reused endpoint skipped changed current policy")
	}
}

func TestContainerCheckpointOversizeClosesEndpointBeforeLaunch(t *testing.T) {
	e, store, d := containerExecutor(t)
	f := &protocolFixture{binding: "fixed"}
	installProtocolWorkflow(t, e, d, f, structuredWorkflow)
	run, err := e.Prepare(t.Context(), RunRequest{Ref: "workflows/test.yml", TaskGroup: "checkpoint-size"})
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = RunStatusRunning
	if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	job := snap.Definitions["workflows/test.yml"].Jobs["capture"]
	e.CommandExecution = snap.Execution
	ctx := fenceContext(t.Context(), run)
	ac := ActionContext{RunID: run.ID, Generation: run.Generation, OperationKey: "fixed", AttemptID: randomID(), Attempt: 1}
	temp := testutil.SocketDir(t)
	t.Setenv("TMPDIR", temp)
	value, _ := json.Marshal(map[string]string{"head": strings.Repeat("x", 1<<20)})
	v := containerCheckpointValidator{executor: e, step: job.Steps[0], implementation: job.Container.Implementation}
	if err = v.validate(ctx, ActionAttempt{Context: ac, Input: json.RawMessage(`{}`), Result: ActionValue{Output: value}}); err == nil || !strings.Contains(err.Error(), "combined input/bindings/result budget") {
		t.Fatal("oversize accepted", err)
	}
	if f.validations != 0 {
		t.Fatal("oversize reached container", f.validations)
	}
	entries, err := os.ReadDir(temp)
	if err != nil || len(entries) != 0 {
		t.Fatal("endpoint leaked", entries, err)
	}
	var invocations int
	if err = store.db.QueryRow("SELECT count(*) FROM invocations").Scan(&invocations); err != nil || invocations != 0 {
		t.Fatal("oversize created invocation", invocations, err)
	}
}
