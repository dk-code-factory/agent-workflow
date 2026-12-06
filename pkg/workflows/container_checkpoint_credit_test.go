package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
)

// Count the actual bound-family verifier while using the production registrar's
// validator and the real independent-container transport/cleanup fixture.
func checkpointCreditFixture(t *testing.T) (*Executor, *SQLiteStore, *helperMetadataCountingEngine, *protocolFixture, context.Context, *containerCheckpointValidator, ActionAttempt) {
	t.Helper()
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
	ctx, cancel := context.WithTimeout(fenceContext(t.Context(), run), 10*time.Second)
	t.Cleanup(cancel)
	ce, cs, docker := containerExecutor(t)
	protocol := &protocolFixture{binding: "fixed"}
	installProtocolWorkflow(t, ce, docker, protocol, structuredWorkflow)
	containerRun, err := ce.Prepare(t.Context(), RunRequest{Ref: "workflows/test.yml"})
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := cs.Load(t.Context(), containerRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	job := snap.Definitions["workflows/test.yml"].Jobs["capture"]
	e.Boundary = nil
	e.ContainerGuardianDirectory = ce.ContainerGuardianDirectory
	e.Slots = ce.Slots
	scope := &jobContainerScope{implementation: job.Container.Implementation, slots: e.Slots, executor: e}
	ctx = context.WithValue(ctx, jobContainerKey{}, scope)
	t.Cleanup(func() {
		if err := scope.close(ctx); err != nil {
			t.Error(err)
		}
	})
	ac := ActionContext{RunID: run.ID, Generation: run.Generation, JobID: "capture", StepID: "current", OperationKey: "snapshot", AttemptID: randomID(), Attempt: 1}
	r := ActionAttempt{Context: ac, Input: json.RawMessage(`{"value":"ready"}`), Bindings: json.RawMessage(`{"resource":"fixed"}`), Result: ActionValue{Output: json.RawMessage(`{"head":"ready"}`)}}
	v := &containerCheckpointValidator{executor: e, step: job.Steps[0], implementation: job.Container.Implementation}
	probe.count = 0
	return e, store, probe, protocol, ctx, v, r
}

func checkpointCreditContext(ctx context.Context, v *containerCheckpointValidator, r ActionAttempt) (context.Context, *containerRevalidationPermit, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	permit := &containerRevalidationPermit{descriptor: &containerRevalidationDescriptor{implementation: v.implementation, declaration: revalidationDeclaration()}, action: r.Context, setup: make(chan struct{}, 1), cancel: cancel}
	return context.WithValue(ctx, containerRevalidationKey{}, permit), permit, cancel
}

func TestContainerCheckpointCreditFreshProofCount(t *testing.T) {
	for _, operation := range []string{"snapshot", "prepare"} {
		t.Run(operation, func(t *testing.T) {
			e, _, probe, protocol, ctx, v, r := checkpointCreditFixture(t)
			r.Context.OperationKey = operation
			ctx, permit, cancel := checkpointCreditContext(ctx, v, r)
			defer cancel()
			// Historical validator: scope presence requested a separate recovery proof
			// before the hook, although the private credit selects a NEW endpoint.
			if err := e.validateContainerRecoveryRequest(ctx, r.Context, r.Input, r.Bindings, r.Result); err != nil {
				t.Fatal(err)
			}
			if _, err := e.containerHook(ctx, v.step, v.implementation, r.Context, "validate_checkpoint", r.Input, r.Bindings, r.Result); err != nil {
				t.Fatal(err)
			}
			before := probe.count
			probe.count = 0
			if err := v.validate(ctx, r); err != nil {
				t.Fatal(err)
			}
			if before != 2 || probe.count != 1 {
				t.Fatalf("family verifier calls old=%d new=%d, want 2/1", before, probe.count)
			}
			if protocol.validations != 2 || protocol.execute != 0 || len(permit.setup) != 0 {
				t.Fatal("physical checkpoint/lease contract changed", protocol.validations, protocol.execute, len(permit.setup))
			}
			t.Logf("%s old=%d new=%d; same two checkpoint launches, zero execute", operation, before, probe.count)
		})
	}
}

func TestContainerCheckpointCreditRefusals(t *testing.T) {
	for _, injury := range []string{"implementation", "action", "phase", "cancelled", "setup-cancelled", "policy", "generation", "owner", "snapshot"} {
		t.Run(injury, func(t *testing.T) {
			_, store, probe, protocol, ctx, v, r := checkpointCreditFixture(t)
			ctx, permit, cancel := checkpointCreditContext(ctx, v, r)
			defer cancel()
			phase := "validate_checkpoint"
			switch injury {
			case "implementation":
				permit.descriptor.implementation = &ContainerImplementation{}
			case "action":
				permit.action.OperationKey = "foreign"
			case "phase":
				phase = "execute"
			case "cancelled":
				cancel()
			case "setup-cancelled":
				permit.setup <- struct{}{}
				cancel()
			case "policy":
				probe.denied = true
			case "generation":
				if _, err := store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", r.Context.RunID); err != nil {
					t.Fatal(err)
				}
			case "owner":
				if _, err := store.db.Exec("UPDATE runs SET owner='foreign' WHERE id=?", r.Context.RunID); err != nil {
					t.Fatal(err)
				}
			case "snapshot":
				if _, err := store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", []byte("{"), r.Context.RunID); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			if injury == "phase" {
				_, err = v.executor.containerHook(ctx, v.step, v.implementation, r.Context, phase, r.Input, r.Bindings, r.Result)
			} else {
				err = v.validate(ctx, r)
			}
			if err == nil {
				t.Fatal("injury accepted")
			}
			if protocol.validations != 0 || protocol.execute != 0 || len(protocol.requests) != 0 {
				t.Fatal("injury reached helper", protocol.calls)
			}
			want := 0
			if injury == "setup-cancelled" {
				want = 1
			}
			if len(permit.setup) != want {
				t.Fatal("setup lease leaked/stolen", len(permit.setup))
			}
			if injury == "implementation" || injury == "action" || injury == "phase" {
				if probe.count != 0 || !strings.Contains(err.Error(), "invalid container revalidation permit") {
					t.Fatal("invalid permit deferred proof", probe.count, err)
				}
			}
			if injury == "cancelled" || injury == "setup-cancelled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestContainerCheckpointCreditOversizeClosesEndpointBeforeLaunch(t *testing.T) {
	e, store, d := containerExecutor(t)
	protocol := &protocolFixture{binding: "fixed"}
	installProtocolWorkflow(t, e, d, protocol, structuredWorkflow)
	run, err := e.Prepare(t.Context(), RunRequest{Ref: "workflows/test.yml", TaskGroup: "credit-size"})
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
	e.CommandExecution = snap.Execution
	job := snap.Definitions["workflows/test.yml"].Jobs["capture"]
	ctx := fenceContext(t.Context(), run)
	scope := &jobContainerScope{implementation: job.Container.Implementation, slots: e.Slots, executor: e}
	ctx = context.WithValue(ctx, jobContainerKey{}, scope)
	t.Cleanup(func() {
		if err := scope.close(ctx); err != nil {
			t.Error(err)
		}
	})
	v := &containerCheckpointValidator{executor: e, step: job.Steps[0], implementation: job.Container.Implementation}
	r := ActionAttempt{Context: ActionContext{RunID: run.ID, Generation: run.Generation, OperationKey: "snapshot", AttemptID: randomID(), Attempt: 1}, Input: json.RawMessage(`{}`)}
	value, _ := json.Marshal(map[string]string{"head": strings.Repeat("x", 1<<20)})
	r.Result = ActionValue{Output: value}
	ctx, permit, cancel := checkpointCreditContext(ctx, v, r)
	defer cancel()
	temp := testutil.SocketDir(t)
	t.Setenv("TMPDIR", temp)
	if err = v.validate(ctx, r); err == nil || !strings.Contains(err.Error(), "combined input/bindings/result budget") {
		t.Fatal("oversize accepted", err)
	}
	if protocol.validations != 0 || len(permit.setup) != 0 {
		t.Fatal("oversize launched/leaked lease", protocol.validations, len(permit.setup))
	}
	if entries, err := os.ReadDir(temp); err != nil || len(entries) != 0 {
		t.Fatal("independent endpoint leaked", entries, err)
	}
	var invocations int
	if err = store.db.QueryRow("SELECT count(*) FROM invocations").Scan(&invocations); err != nil || invocations != 0 {
		t.Fatal("oversize admitted invocation", invocations, err)
	}
}

func TestContainerCheckpointCreditProductionPair(t *testing.T) {
	e, _, docker, _, snap, ctx, records := physicalRevalidation(t)
	implementation := snap.Definitions["workflows/test.yml"].Jobs["job"].Container.Implementation
	service, err := e.newTaskStateService(ctx)
	if err != nil || service == nil {
		t.Fatal(service, err)
	}
	scope := &jobContainerScope{held: true, implementation: implementation, slots: e.Slots, executor: e, taskState: service}
	e.Slots <- struct{}{}
	ctx = context.WithValue(ctx, jobContainerKey{}, scope)
	t.Cleanup(func() {
		if err := scope.close(ctx); err != nil {
			t.Error(err)
		}
	})
	var mu sync.Mutex
	phases := map[string]int{}
	sockets := map[string]bool{}
	docker.hostCommand = func(_ context.Context, argv []string, input []byte, _ string, _ []string) ([]byte, []byte, int, bool) {
		if len(argv) == 0 || argv[0] != "fixture-helper" {
			return nil, nil, 0, false
		}
		var request struct {
			Phase     string              `json:"phase"`
			TaskState taskStateDescriptor `json:"task_state"`
		}
		if err := json.Unmarshal(input, &request); err != nil {
			return nil, []byte(err.Error()), 1, true
		}
		mu.Lock()
		phases[request.Phase]++
		sockets[request.TaskState.Socket] = true
		mu.Unlock()
		return revalidationPhysicalResponse(request.Phase), nil, 0, true
	}
	descriptor, err := e.containerRevalidationEligible(records[0])
	if err != nil || descriptor == nil {
		t.Fatal(descriptor, err)
	}
	paired, err := e.validateContainerRevalidationPair(ctx, records, descriptor)
	if err != nil || !paired {
		t.Fatal(paired, err)
	}
	if phases["bindings"] != 2 || phases["validate_checkpoint"] != 2 || phases["execute"] != 0 || len(sockets) != 4 {
		t.Fatal("physical phases/fresh endpoints changed", phases, sockets)
	}
	for socket := range sockets {
		if socket == filepath.Join(service.dir, "rpc.sock") {
			t.Fatal("credit reused shared endpoint")
		}
		if _, err := os.Stat(socket); !os.IsNotExist(err) {
			t.Fatal("independent endpoint not joined", socket, err)
		}
	}
	if _, err := os.Stat(filepath.Join(service.dir, "rpc.sock")); err != nil {
		t.Fatal("original shared endpoint closed", err)
	}
	if len(e.Slots) != 1 {
		t.Fatal("coordinator borrowed capacity leaked", len(e.Slots))
	}
}
