//go:build linux

package workflows

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestHelperCallerDeadlineOptInAdmission(t *testing.T) {
	source := strings.Replace(structuredWorkflow, "protocol: action-v1", "protocol: action-v1\n        caller-deadline: original-context-v1", 1)
	w, err := Parse([]byte(source))
	if err != nil {
		t.Fatalf("captured original caller deadline rejected: %v", err)
	}
	if err = Validate(w); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []string{strings.Replace(source, "original-context-v1", "new-duration-v1", 1), strings.Replace(source, "protocol: action-v1", "protocol: ''", 1)} {
		w, err := Parse([]byte(changed))
		if err == nil && Validate(w) == nil {
			t.Fatal("unsupported deadline admission accepted")
		}
	}
}

func TestHelperCallerDeadlinePhysicalHooksAndRecovery(t *testing.T) {
	e, store, d := containerExecutor(t)
	f := &protocolFixture{binding: "deadline-resource"}
	source := strings.Replace(structuredWorkflow, "protocol: action-v1", "protocol: action-v1\n        caller-deadline: original-context-v1\n        timeout: 1s", 1)
	installProtocolWorkflow(t, e, d, f, source)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	run, err := e.Run(ctx, RunRequest{Ref: "workflows/test.yml"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Resume(ctx, run.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	requests := append([]map[string]any(nil), f.requests...)
	executions := f.execute
	f.mu.Unlock()
	if executions != 1 || len(requests) < 4 {
		t.Fatalf("lost original helper evidence: %d %d", executions, len(requests))
	}
	for _, request := range requests {
		value, ok := request["caller_deadline"].(map[string]any)
		if !ok || len(value) != 4 || value["clock"] != "linux-clock-monotonic-v1" || value["version"] != json.Number("1") {
			t.Fatalf("missing bounded original deadline: %#v", request)
		}
		end, err := value["end_ns"].(json.Number).Int64()
		if err != nil || end <= 0 {
			t.Fatal(value, err)
		}
		tick, clockErr := helperMonotonicNS()
		if clockErr != nil || end <= tick+int64(2*time.Second) {
			t.Fatal("helper hook timeout replaced caller end", value, clockErr)
		}
		scope, ok := value["scope"].(map[string]any)
		if !ok || len(scope) != 3 || scope["phase"] != request["phase"] || !JSONValuesEqual(scope["runtime_owner"], request["runtime_owner"]) {
			t.Fatal("deadline owner differs", value, request)
		}
		action := request["context"].(map[string]any)
		actual := scope["context"].(map[string]any)
		if len(actual) != 8 {
			t.Fatal("unexpected deadline action fields", actual)
		}
		for key, value := range actual {
			if !JSONValuesEqual(action[key], value) {
				t.Fatal("deadline original action differs", key, actual, action)
			}
		}
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil || strings.Contains(string(raw), "end_ns") || strings.Contains(string(raw), "linux-clock-monotonic-v1") {
		t.Fatal("ephemeral end retained", err)
	}
}

func TestHelperCallerDeadlineNeverCreatesTime(t *testing.T) {
	ac := ActionContext{RunID: "original", JobID: "job", StepID: "helper", Iteration: 1, AttemptID: "attempt", Attempt: 1, Generation: 1, OperationKey: "original-key", ExecutionFingerprint: "private", CredentialRefs: "private"}
	base := context.WithValue(t.Context(), fenceKey{}, executionFence{id: "current", generation: 3})
	caller, cancel := context.WithTimeout(base, 10*time.Second)
	defer cancel()
	shorter, stop := context.WithTimeout(caller, time.Second)
	defer stop()
	for _, ctx := range []context.Context{caller, shorter} {
		deadline, _ := ctx.Deadline()
		remaining := time.Until(deadline)
		tick, err := helperMonotonicNS()
		if err != nil {
			t.Fatal(err)
		}
		value, err := helperDeadline(ctx, OriginalContextDeadlineV1, ac, "execute")
		if err != nil || value.EndNS > tick+int64(remaining) || value.EndNS <= tick {
			t.Fatal("extended existing deadline", value, err)
		}
		if value.Scope.Context.CredentialRefs != "" || value.Scope.Context.ExecutionFingerprint != "" || value.Scope.Context.RunID != "original" || value.Scope.RuntimeOwner.RunID != "current" || value.Scope.RuntimeOwner.Generation != 3 {
			t.Fatal("deadline scope drift", value)
		}
	}
	canceled, abort := context.WithCancel(caller)
	abort()
	expired, finish := context.WithDeadline(base, time.Now().Add(-time.Second))
	defer finish()
	for _, ctx := range []context.Context{base, canceled, expired} {
		if value, err := helperDeadline(ctx, OriginalContextDeadlineV1, ac, "execute"); err == nil || value != nil {
			t.Fatal("created deadline authority", value, err)
		}
	}
	if value, err := helperDeadline(canceled, "", ac, "execute"); value != nil || err != nil {
		t.Fatal("legacy path changed", value, err)
	}
	if value, err := helperDeadline(caller, "new-duration-v1", ac, "execute"); value != nil || err == nil {
		t.Fatal("accepted unknown extension", value, err)
	}
}

func TestHelperCallerDeadlineLegacyWireAndRecoveryBudget(t *testing.T) {
	store := taskStateStore(t)
	run, ctx := taskStateRun(t, store, "")
	e := &Executor{Store: store}
	ac := ActionContext{RunID: run.ID, JobID: "capture", StepID: "capture", AttemptID: strings.Repeat("a", 32), Attempt: 1, Generation: 1, OperationKey: strings.Repeat("k", 64)}
	f := executionFence{id: strings.Repeat("0", 32), generation: 1<<63 - 1}
	input, bindings := json.RawMessage(`{}`), json.RawMessage(`{}`)
	result := ActionValue{Output: json.RawMessage(`{"value":""}`)}
	legacy, err := encodeContainerRequest(f, ac, "validate_checkpoint", input, bindings, result)
	if err != nil {
		t.Fatal(err)
	}
	same, err := encodeContainerRequestWithDeadline(f, ac, "validate_checkpoint", input, bindings, result, nil)
	if err != nil || string(same) != string(legacy) || strings.Contains(string(same), "caller_deadline") {
		t.Fatal("legacy bytes changed", err)
	}
	deadline := helperDeadlineTuple(1<<63-1, f, ac, "validate_checkpoint")
	raw, err := encodeContainerRequestWithDeadline(f, ac, "validate_checkpoint", input, bindings, result, deadline)
	if err != nil {
		t.Fatal(err)
	}
	result.Output, _ = json.Marshal(map[string]string{"value": strings.Repeat("x", 1<<20-len(raw))})
	if err = e.validateContainerRecoveryRequestWithDeadline(ctx, ac, input, bindings, result, true); err != nil {
		t.Fatal("rejected exact deadline request boundary", err)
	}
	result.Output, _ = json.Marshal(map[string]string{"value": strings.Repeat("x", 1<<20-len(raw)+1)})
	if err = e.validateContainerRecoveryRequestWithDeadline(ctx, ac, input, bindings, result, true); err == nil {
		t.Fatal("deadline recovery reservation exceeds wire bound")
	}
}

func TestHelperCallerDeadlineMissingCallerStopsBeforeHooks(t *testing.T) {
	e, _, d := containerExecutor(t)
	f := &protocolFixture{binding: "deadline-resource"}
	source := strings.Replace(structuredWorkflow, "protocol: action-v1", "protocol: action-v1\n        caller-deadline: original-context-v1", 1)
	installProtocolWorkflow(t, e, d, f, source)
	run, err := e.Run(t.Context(), RunRequest{Ref: "workflows/test.yml"})
	if err == nil || run == nil || !strings.Contains(err.Error(), "requires original context deadline") {
		t.Fatal("missing caller context acquired allowance", run, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 0 || f.execute != 0 {
		t.Fatal("missing original deadline launched helper", f.requests)
	}
}

func TestHelperCallerDeadlineCapturedFlagChangesIdentity(t *testing.T) {
	e, store, d := containerExecutor(t)
	f := &protocolFixture{binding: "deadline-resource"}
	installProtocolWorkflow(t, e, d, f, structuredWorkflow)
	run, err := e.Run(t.Context(), RunRequest{Ref: "workflows/test.yml"})
	if err != nil {
		t.Fatal(err)
	}
	_, legacy, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := legacy.ActionContracts[containerActionName("workflows/test.yml", "capture", "current")].Fingerprint
	if before == "" {
		t.Fatal("missing original captured helper contract")
	}
	source := strings.Replace(structuredWorkflow, "protocol: action-v1", "protocol: action-v1\n        caller-deadline: original-context-v1", 1)
	w, err := Parse([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	// Reuse only the actually admitted image implementation. Compare the original
	// physical implementation branch, not a mock fingerprint recipe.
	step := w.Jobs["capture"].Steps[0]
	step.ContainerImplementation = legacy.Definitions["workflows/test.yml"].Jobs["capture"].Steps[0].ContainerImplementation
	job := w.Jobs["capture"]
	job.Steps[0] = step
	job.Container = legacy.Definitions["workflows/test.yml"].Jobs["capture"].Container
	w.Jobs["capture"] = job
	configured := &Executor{Store: store, actionContracts: map[string]ActionContract{}}
	if err = configured.configureContainerActions(map[string]*Workflow{"workflows/test.yml": w}); err != nil {
		t.Fatal(err)
	}
	after := configured.applicationActions[containerActionName("workflows/test.yml", "capture", "current")].contract.Fingerprint
	if before == after {
		t.Fatal("deadline declaration escaped implementation identity")
	}
	// Recovery reuses the captured old declaration even after the workspace adds
	// the opt-in. It must not demand a new deadline or replay its completed handler.
	installProtocolWorkflow(t, e, d, f, source)
	if _, err = e.Resume(t.Context(), run.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.execute != 1 {
		t.Fatal("captured helper replayed", f.execute)
	}
	for _, request := range f.requests {
		if _, ok := request["caller_deadline"]; ok {
			t.Fatal("live opt-in replaced original captured declaration", request)
		}
	}
}
