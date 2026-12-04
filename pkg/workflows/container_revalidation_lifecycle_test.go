package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func physicalRevalidation(t *testing.T) (*Executor, *SQLiteStore, *workflowDocker, *Run, Snapshot, context.Context, []ActionAttempt) {
	t.Helper()
	e, store, d := containerExecutor(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	e.Slots = make(chan struct{}, 2)
	e.Capacity = &Capacity{Slots: e.Slots}
	e.MaxParallel = 2
	if err := os.Mkdir(filepath.Join(e.WorkspaceDir, "workflows/helpers"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.WorkspaceDir, "workflows/helpers/fixture.txt"), []byte("immutable fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	source := `jobs:
  job:
    container: {image: ubuntu, files: [helpers/]}
    steps:
    - id: helper
      argv: [fixture-helper]
      protocol: action-v1
      effect: external_mutation
      revalidation: {version: 1, input-field: operation, values: [snapshot, prepare]}
      input-schema: {type: object, properties: {operation: {type: string}}, required: [operation]}
      output-schema: {type: object}
`
	if err := os.WriteFile(filepath.Join(e.WorkspaceDir, "workflows/test.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	run, err := e.Prepare(ctx, RunRequest{Ref: "workflows/test.yml", TaskGroup: "pair-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := store.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.bundleOrigin = run.ID
	e.CommandExecution = snap.Execution
	e.packageBinding = snap.Package
	if err = e.configureActions(snap.Definitions); err != nil {
		t.Fatal(err)
	}
	run.Status = RunStatusRunning
	if err = store.Claim(ctx, run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx = fenceContext(ctx, run)
	if _, err = store.TaskState(ctx, TaskStateRequest{Operation: "budget", Name: "fixture", Limit: 1}); err != nil {
		t.Fatal(err)
	}
	var contract ActionContract
	for _, c := range e.actionContracts {
		contract = c
	}
	var records []ActionAttempt
	for i, operation := range []string{"snapshot", "prepare"} {
		input := json.RawMessage(fmt.Sprintf(`{"operation":%q}`, operation))
		bindings := json.RawMessage(`{"resource":"fixed"}`)
		id := randomID()
		ac := ActionContext{RunID: run.ID, JobID: "job", StepID: fmt.Sprint(i), OperationKey: fmt.Sprint(i), AttemptID: id, Attempt: 1, Generation: run.Generation}
		r := ActionAttempt{Context: ac, Contract: contract, Input: input, Bindings: bindings, InputFingerprint: actionHash(input), BindingsFingerprint: actionHash(bindings), State: "admitted", Revision: 1, Attempt: Attempt{ID: id, RunID: run.ID, JobID: "job", StepID: ac.StepID, Number: 1, Status: RunStatusRunning}}
		if err = store.AdmitAction(ctx, r); err != nil {
			t.Fatal(err)
		}
		r.State = "completed"
		r.Revision = 2
		r.Result = ActionValue{Output: json.RawMessage(`{"complete":false,"provisional":true}`)}
		r.Attempt.Status = RunStatusSucceeded
		if err = store.CheckpointAction(ctx, r); err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	return e, store, d, run, snap, ctx, records
}

// A separate finished latch makes failure-path joins independent of whether an
// assertion already consumed done. This defer runs before fixture t.Cleanup.
func startRevalidationCoordinator(t *testing.T, cancel context.CancelFunc, work func() error, releases ...func()) (<-chan error, <-chan struct{}, func()) {
	t.Helper()
	done, finished := make(chan error, 1), make(chan struct{})
	go func() { defer close(finished); done <- work() }()
	join := func() {
		cancel()
		for _, release := range releases {
			release()
		}
		select {
		case <-finished:
		case <-time.After(25 * time.Second):
			t.Error("revalidation coordinator did not join before fixture teardown")
		}
	}
	return done, finished, join
}

type revalidationPhysicalCall struct{ key, phase, token, socket string }

func revalidationPhysicalResponse(phase string) []byte {
	response := map[string]any{"protocol": ContainerActionV1, "phase": phase}
	if phase == "bindings" {
		response["bindings"] = map[string]any{"resource": "fixed"}
		response["capabilities"] = []string{"bindings", "execute", "validate_checkpoint", "reconcile"}
		response["read_only_phases"] = []string{"bindings", "validate_checkpoint", "reconcile"}
	} else {
		response["valid"] = true
	}
	raw, _ := json.Marshal(response)
	return raw
}

func TestContainerRevalidationPhysicalFreshnessAndJoinedCleanup(t *testing.T) {
	e, store, d, run, snap, ctx, _ := physicalRevalidation(t)
	ctx, cancel := context.WithCancel(ctx)
	service, err := e.newTaskStateService(ctx)
	if err != nil || service == nil {
		t.Fatal(err)
	}
	implementation := snap.Definitions["workflows/test.yml"].Jobs["job"].Container.Implementation
	scope := &jobContainerScope{held: true, implementation: implementation, slots: e.Slots, executor: e, taskState: service}
	e.Slots <- struct{}{}
	ctx = context.WithValue(ctx, jobContainerKey{}, scope)
	t.Cleanup(func() {
		if err := scope.close(ctx); err != nil {
			t.Error(err)
		}
	})
	d.removalStarted = make(chan struct{}, 8)
	d.removalGate = make(chan struct{})
	var releaseCleanup sync.Once
	unblockCleanup := func() { releaseCleanup.Do(func() { close(d.removalGate) }) }
	calls := make(chan revalidationPhysicalCall, 8)
	release := make(chan struct{})
	var releaseBindings sync.Once
	unblockBindings := func() { releaseBindings.Do(func() { close(release) }) }
	var mu sync.Mutex
	var seen []revalidationPhysicalCall
	d.hostCommand = func(ctx context.Context, argv []string, input []byte, _ string, _ []string) ([]byte, []byte, int, bool) {
		if len(argv) != 1 || argv[0] != "fixture-helper" {
			return nil, nil, 0, false
		}
		var request struct {
			Phase     string              `json:"phase"`
			Context   ActionContext       `json:"context"`
			TaskState taskStateDescriptor `json:"task_state"`
		}
		if err := json.Unmarshal(input, &request); err != nil {
			return nil, []byte(err.Error()), 1, true
		}
		if request.Phase != "bindings" && request.Phase != "validate_checkpoint" {
			t.Errorf("unexpected effect %s", request.Phase)
			return nil, nil, 1, true
		}
		endpoint := &taskStateService{dir: filepath.Dir(request.TaskState.Socket)}
		for _, probe := range []struct {
			body   string
			status int
		}{{`{"operation":"get_budget","name":"fixture"}`, http.StatusOK}, {`{"operation":"reserve","name":"fixture","operation_id":"forbidden","amount":1,"limit":1}`, http.StatusForbidden}} {
			status, raw, err := taskStateRPCRequest(ctx, endpoint, request.TaskState.Token, probe.body)
			if err != nil || status != probe.status {
				t.Errorf("authenticated RPC status=%d body=%s err=%v", status, raw, err)
			}
		}
		call := revalidationPhysicalCall{request.Context.OperationKey, request.Phase, request.TaskState.Token, request.TaskState.Socket}
		mu.Lock()
		seen = append(seen, call)
		mu.Unlock()
		select {
		case calls <- call:
		case <-ctx.Done():
			return nil, nil, 1, true
		}
		if request.Phase == "bindings" {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, nil, 1, true
			}
		}
		return revalidationPhysicalResponse(request.Phase), nil, 0, true
	}
	done, _, join := startRevalidationCoordinator(t, cancel, func() error { return e.validateActionRecovery(ctx, run.ID, snap) }, unblockBindings, unblockCleanup)
	defer join()
	first := awaitRevalidation(t, ctx, calls)
	second := awaitRevalidation(t, ctx, calls)
	if first.phase != "bindings" || second.phase != "bindings" || first.key == second.key || first.token == second.token || first.socket == second.socket {
		t.Fatal("physical observations did not overlap independently", first, second)
	}
	if scope.taskState != service || !scope.held || len(e.Slots) != 2 {
		t.Fatal("parent scope/capacity changed")
	}
	unblockBindings()
	awaitRevalidation(t, ctx, d.removalStarted)
	awaitRevalidation(t, ctx, d.removalStarted)
	select {
	case err := <-done:
		t.Fatal("barrier returned before joined physical cleanup", err)
	default:
	}
	unblockCleanup()
	if err = awaitRevalidation(t, ctx, done); err != nil {
		t.Fatal(err)
	}
	// Every read performs all four physical hooks again, without execute/reconcile.
	if err = e.validateActionRecovery(ctx, run.ID, snap); err != nil {
		t.Fatal(err)
	}
	if len(e.Slots) != 1 || scope.failed != nil || scope.taskState != service {
		t.Fatal("parent ownership changed")
	}
	if _, err = os.Stat(service.dir); err != nil {
		t.Fatal("parent endpoint removed", err)
	}
	mu.Lock()
	observed := append([]revalidationPhysicalCall(nil), seen...)
	mu.Unlock()
	if len(observed) != 8 {
		t.Fatal("wrong fresh invocation count", len(observed))
	}
	tokens, sockets := map[string]bool{}, map[string]bool{}
	phases := map[string]int{}
	for _, call := range observed {
		if tokens[call.token] || sockets[call.socket] {
			t.Fatal("authentication/endpoint reused")
		}
		tokens[call.token] = true
		sockets[call.socket] = true
		if call.phase == "validate_checkpoint" && phases[call.key]%2 != 1 {
			t.Fatal("checkpoint before bindings")
		}
		phases[call.key]++
		if _, err = os.Stat(filepath.Dir(call.socket)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("private endpoint survived join", err)
		}
	}
	invocations, err := store.Invocations(ctx, run.ID, false)
	if err != nil || len(invocations) != 8 {
		t.Fatal("missing owned invocation receipts", len(invocations), err)
	}
	for _, invocation := range invocations {
		if invocation.State != "cleaned" {
			t.Fatal("unjoined container", invocation.State)
		}
	}
	d.mu.Lock()
	remaining := len(d.containers)
	creates := d.creates
	d.mu.Unlock()
	if remaining != 0 || creates != 8 {
		t.Fatal("physical container leak/count", remaining, creates)
	}
	// The next barrier must inspect retained helper bytes freshly.
	path, err := store.HelperBundlePath(implementation.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(filepath.Join(path, "helpers/fixture.txt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "helpers/fixture.txt"), []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = e.validateActionRecovery(ctx, run.ID, snap); !errors.Is(err, ErrActionIntegrity) {
		t.Fatal("helper drift accepted", err)
	}
}

func TestContainerRevalidationLaunchFailureCleanupUnderSetupLock(t *testing.T) {
	for _, parentCancel := range []bool{false, true} {
		t.Run(fmt.Sprint(parentCancel), func(t *testing.T) {
			e, store, d, run, snap, ctx, _ := physicalRevalidation(t)
			ctx, cancel := context.WithCancel(ctx)
			d.createResponseError = true
			d.removalStarted = make(chan struct{}, 1)
			d.removalGate = make(chan struct{})
			var release sync.Once
			unblock := func() { release.Do(func() { close(d.removalGate) }) }
			hookReturned := make(chan error, 2)
			for _, a := range e.applicationActions {
				original := a.bindings
				a.bindings = func(ctx context.Context, ac ActionContext, input json.RawMessage) (json.RawMessage, error) {
					value, err := original(ctx, ac, input)
					hookReturned <- err
					return value, err
				}
			}
			done, finished, join := startRevalidationCoordinator(t, cancel, func() error { return e.validateActionRecovery(ctx, run.ID, snap) }, unblock)
			defer join()
			awaitRevalidation(t, ctx, d.removalStarted)
			d.mu.Lock()
			creates := d.creates
			d.mu.Unlock()
			if creates != 1 {
				t.Fatal("peer admitted during internal cleanup", creates)
			}
			select {
			case err := <-done:
				t.Fatal("returned before cleanup joined", err)
			default:
			}
			if parentCancel {
				cancel()
				// The peer must return from canceled setup while the failing
				// launch still owns the lock inside its internal Close.
				if err := awaitRevalidation(t, revalidationContext(t), hookReturned); !errors.Is(err, context.Canceled) {
					t.Fatal("setup waiter did not exit under held cleanup lock", err)
				}
				select {
				case <-finished:
					t.Fatal("coordinator skipped failed launch cleanup")
				default:
				}
			}
			unblock()
			err := awaitRevalidation(t, revalidationContext(t), done)
			if !errors.Is(err, ErrActionIntegrity) {
				t.Fatal("launch failure lost", err)
			}
			if len(e.Slots) != 0 {
				t.Fatal("failed launch leaked slot")
			}
			d.mu.Lock()
			creates = d.creates
			remaining := len(d.containers)
			d.mu.Unlock()
			if creates != 1 || remaining != 0 {
				t.Fatal("canceled waiter launched/leaked", creates, remaining)
			}
			invocations, loadErr := store.Invocations(revalidationContext(t), run.ID, false)
			if loadErr != nil || len(invocations) != 1 || invocations[0].State != "cleaned" {
				t.Fatal("failure cleanup unjoined", invocations, loadErr)
			}
		})
	}
}

func TestContainerRevalidationPhysicalCancellationJoins(t *testing.T) {
	e, store, d, run, snap, ctx, _ := physicalRevalidation(t)
	ctx, cancel := context.WithCancel(ctx)
	started := make(chan struct{}, 2)
	d.hostCommand = func(ctx context.Context, argv []string, _ []byte, _ string, _ []string) ([]byte, []byte, int, bool) {
		if len(argv) != 1 || argv[0] != "fixture-helper" {
			return nil, nil, 0, false
		}
		started <- struct{}{}
		<-ctx.Done()
		return nil, nil, 1, true
	}
	done, _, join := startRevalidationCoordinator(t, cancel, func() error { return e.validateActionRecovery(ctx, run.ID, snap) })
	defer join()
	awaitRevalidation(t, ctx, started)
	awaitRevalidation(t, ctx, started)
	cancel()
	if err := awaitRevalidation(t, revalidationContext(t), done); err == nil {
		t.Fatal("cancellation passed")
	}
	if len(e.Slots) != 0 {
		t.Fatal("cancel leaked capacity")
	}
	invocations, err := store.Invocations(revalidationContext(t), run.ID, false)
	if err != nil || len(invocations) != 2 {
		t.Fatal(len(invocations), err)
	}
	for _, record := range invocations {
		if record.State != "cleaned" {
			t.Fatal("cancellation cleanup unjoined", record.State)
		}
	}
}

func TestContainerRevalidationRunFailureCancelsBeforeCleanup(t *testing.T) {
	e, store, d, run, snap, ctx, _ := physicalRevalidation(t)
	ctx, cancel := context.WithCancel(ctx)
	// This fails session.Run's running receipt after successful physical creation
	// and Runtime.Start, without changing the launch or cleanup implementation.
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_revalidation_running BEFORE UPDATE ON invocations WHEN NEW.state='running' BEGIN SELECT RAISE(FAIL,'injected-running-storage-failure'); END`); err != nil {
		t.Fatal(err)
	}
	d.removalStarted = make(chan struct{}, 2)
	d.removalGate = make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(d.removalGate) }) }
	workerContexts := make(chan context.Context, 2)
	for _, a := range e.applicationActions {
		original := a.bindings
		a.bindings = func(ctx context.Context, ac ActionContext, input json.RawMessage) (json.RawMessage, error) {
			workerContexts <- ctx
			return original(ctx, ac, input)
		}
	}
	phases := make(chan string, 2)
	d.hostCommand = func(ctx context.Context, argv []string, input []byte, _ string, _ []string) ([]byte, []byte, int, bool) {
		if len(argv) != 1 || argv[0] != "fixture-helper" {
			return nil, nil, 0, false
		}
		var request struct {
			Phase string `json:"phase"`
		}
		if err := json.Unmarshal(input, &request); err != nil {
			return nil, []byte(err.Error()), 1, true
		}
		select {
		case phases <- request.Phase:
		case <-ctx.Done():
			return nil, nil, 1, true
		}
		return revalidationPhysicalResponse(request.Phase), nil, 0, true
	}
	done, finished, join := startRevalidationCoordinator(t, cancel, func() error { return e.validateActionRecovery(ctx, run.ID, snap) }, unblock)
	defer join()
	first, second := awaitRevalidation(t, ctx, workerContexts), awaitRevalidation(t, ctx, workerContexts)
	awaitRevalidation(t, ctx, d.removalStarted)
	// Both operation contexts must already be canceled while caller-owned Close
	// is still blocked. The old defer order cannot satisfy these observations.
	awaitRevalidation(t, ctx, first.Done())
	awaitRevalidation(t, ctx, second.Done())
	select {
	case <-finished:
		t.Fatal("coordinator returned before physical cleanup")
	default:
	}
	for len(phases) > 0 {
		if phase := <-phases; phase != "bindings" {
			t.Fatal("checkpoint started before fatal cleanup", phase)
		}
	}
	unblock()
	if err := awaitRevalidation(t, ctx, done); !errors.Is(err, ErrActionIntegrity) || !strings.Contains(fmt.Sprint(err), "injected-running-storage-failure") {
		t.Fatal("running receipt failure lost", err)
	}
	if len(e.Slots) != 0 {
		t.Fatal("failed Run leaked validation credits")
	}
	invocations, err := store.Invocations(ctx, run.ID, false)
	if err != nil || len(invocations) == 0 {
		t.Fatal("missing failed Run receipts", err)
	}
	for _, record := range invocations {
		if record.State != "cleaned" {
			t.Fatal("failed Run cleanup unjoined", record.State)
		}
	}
}

func TestContainerRevalidationOptimizedIdentityDefaultOff(t *testing.T) {
	ctx := revalidationContext(t)
	store := taskStateStore(t)
	in := map[string]any{}
	if err := json.Unmarshal([]byte(revalidationInput), &in); err != nil {
		t.Fatal(err)
	}
	p := &ContainerImplementation{ContractVersion: 1}
	step := Step{ID: "helper", Protocol: ContainerActionV1, Effect: ActionExternalMutation, Argv: []string{"fixture-helper"}, InputSchema: in, OutputSchema: map[string]any{"type": "object"}}
	w := &Workflow{Jobs: map[string]Job{"job": {Container: &JobContainer{Implementation: p}, Steps: []Step{step}}}}
	all := map[string]*Workflow{"workflows/test.yml": w}
	e := &Executor{Store: store, actionContracts: map[string]ActionContract{}}
	if err := e.configureContainerActions(all); err != nil {
		t.Fatal(err)
	}
	name := containerActionName("workflows/test.yml", "job", "helper")
	absent := e.actionContracts[name]
	argv, err := structuredCommand(step, p.Image)
	if err != nil {
		t.Fatal(err)
	}
	want := actionHash(struct {
		Selection                             any
		ImageID, OS, Architecture             string
		Command                               []string
		Protocol, WorkingDir, Timeout         string
		Policy                                any
		GuardianSHA, GuardianPlatform, Bundle string
		Env                                   map[string]string
	}{p.Selection, p.Image.ID, p.Image.OS, p.Image.Architecture, argv, step.Protocol, step.WorkingDirectory, step.Timeout, p.Policy, p.Guardian.SHA256, p.Guardian.Platform, "", step.Env})
	if absent.Implementation != want {
		t.Fatal("absent optimized implementation changed")
	}
	step.Revalidation = revalidationDeclaration()
	j := w.Jobs["job"]
	j.Steps = []Step{step}
	w.Jobs["job"] = j
	if err = e.configureContainerActions(all); err != nil {
		t.Fatal(err)
	}
	admitted := e.actionContracts[name]
	if admitted.Fingerprint == absent.Fingerprint || admitted.Implementation == absent.Implementation {
		t.Fatal("opt-in did not bind identity")
	}
	step.Revalidation.Values[0] = "mutated"
	if strings.Contains(string(mustRevalidationJSON(t, admitted)), "mutated") {
		t.Fatal("declaration alias survived admission")
	}
	// A custom boundary never receives physical parallel eligibility, even with
	// a bundle and the admitted declaration.
	p.Bundle = &HelperBundle{ID: "fixture"}
	e.Boundary = &envelopeHelperBoundary{}
	step.Revalidation = revalidationDeclaration()
	j.Steps = []Step{step}
	w.Jobs["job"] = j
	if err = e.configureContainerActions(all); err != nil {
		t.Fatal(err)
	}
	if e.applicationActions[name].revalidation != nil {
		t.Fatal("custom boundary granted parallel physical descriptor")
	}
	if err = store.CheckCleanupPrerequisites(ctx); err != nil {
		t.Fatal(err)
	}
}
func mustRevalidationJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
