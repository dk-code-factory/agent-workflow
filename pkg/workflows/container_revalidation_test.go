package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

const revalidationInput = `{"type":"object","properties":{"operation":{"type":"string"}},"required":["operation"]}`

func revalidationDeclaration() *ContainerRevalidation {
	return &ContainerRevalidation{1, "operation", []string{"snapshot", "prepare"}}
}
func revalidationUnit(t *testing.T, capacity int) (*Executor, *registeredAction, []ActionAttempt) {
	t.Helper()
	w := &Workflow{Jobs: map[string]Job{}}
	in, ir, err := resolveContainerSchema(w, map[string]any{"type": "object", "properties": map[string]any{"operation": map[string]any{"type": "string"}}, "required": []any{"operation"}})
	if err != nil {
		t.Fatal(err)
	}
	out, or, err := resolveContainerSchema(w, map[string]any{"type": "object"})
	if err != nil {
		t.Fatal(err)
	}
	a := &registeredAction{contract: buildActionContract("fixture", "physical-v1", ActionExternalMutation, in, out), input: ir, output: or}
	a.contract.Revalidation = revalidationDeclaration()
	a.contract.Fingerprint = ""
	a.contract.Fingerprint = actionHash(a.contract)
	a.revalidation = &containerRevalidationDescriptor{&ContainerImplementation{}, a.contract.Revalidation}
	a.bindings = func(context.Context, ActionContext, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"resource":"fixed"}`), nil
	}
	a.validate = func(context.Context, ActionContext, json.RawMessage, json.RawMessage, ActionValue) error { return nil }
	e := &Executor{Slots: make(chan struct{}, capacity), applicationActions: map[string]*registeredAction{"fixture": a}, actionContracts: map[string]ActionContract{"fixture": a.contract}}
	var records []ActionAttempt
	for i, value := range []string{"snapshot", "prepare"} {
		input := json.RawMessage(fmt.Sprintf(`{"operation":%q}`, value))
		bindings := json.RawMessage(`{"resource":"fixed"}`)
		records = append(records, ActionAttempt{Context: ActionContext{RunID: "run", JobID: "job", StepID: fmt.Sprint(i), OperationKey: fmt.Sprint(i)}, Contract: a.contract, State: "completed", Input: input, Bindings: bindings, InputFingerprint: actionHash(input), BindingsFingerprint: actionHash(bindings), Result: ActionValue{Output: json.RawMessage(`{}`)}})
	}
	return e, a, records
}
func revalidationContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func awaitRevalidation[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("local deadline", ctx.Err())
		var zero T
		return zero
	}
}

func TestContainerRevalidationDeclarationAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, decl, schema string
		valid              bool
	}{
		{"valid", `{version: 1, input-field: operation, values: [snapshot, prepare]}`, revalidationInput, true},
		{"empty", `{}`, revalidationInput, false},
		{"version", `{version: 2, input-field: operation, values: [snapshot, prepare]}`, revalidationInput, false},
		{"duplicates", `{version: 1, input-field: operation, values: [snapshot, snapshot]}`, revalidationInput, false},
		{"third", `{version: 1, input-field: operation, values: [snapshot, prepare, other]}`, revalidationInput, false},
		{"expression", `{version: 1, input-field: operation, values: ['${{ x }}', prepare]}`, revalidationInput, false},
		{"control", `{version: 1, input-field: operation, values: ["bad\nvalue", prepare]}`, revalidationInput, false},
		{"unknown", `{version: 1, input-field: operation, values: [snapshot, prepare], workers: 3}`, revalidationInput, false},
		{"not-required", `{version: 1, input-field: operation, values: [snapshot, prepare]}`, `{"type":"object","properties":{"operation":{"type":"string"}}}`, false},
		{"nullable", `{version: 1, input-field: operation, values: [snapshot, prepare]}`, strings.Replace(revalidationInput, `"type":"string"`, `"type":["string","null"]`, 1), false},
		{"enum-missing", `{version: 1, input-field: operation, values: [snapshot, prepare]}`, strings.Replace(revalidationInput, `"type":"string"`, `"type":"string","enum":["snapshot"]`, 1), false},
		{"enum-both", `{version: 1, input-field: operation, values: [snapshot, prepare]}`, strings.Replace(revalidationInput, `"type":"string"`, `"type":"string","enum":["snapshot","prepare","other"]`, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := fmt.Sprintf("jobs: {job: {container: ubuntu, steps: [{id: helper, argv: [helper], protocol: action-v1, effect: external_mutation, input-schema: %s, output-schema: {type: object}, revalidation: %s}]}}", tc.schema, tc.decl)
			w, err := Parse([]byte(source))
			if err == nil {
				err = validateContainerProtocol(w, "job", w.Jobs["job"].Steps[0])
			}
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
			if tc.valid {
				s := w.Jobs["job"].Steps[0]
				s.Protocol = ""
				if validateContainerProtocol(w, "job", s) == nil {
					t.Fatal("nonprotocol declaration admitted")
				}
				s.Protocol = ContainerActionV1
				delete(w.Jobs, "job")
				w.Jobs["job"] = Job{}
				if validateContainerProtocol(w, "job", s) == nil {
					t.Fatal("noncontainer declaration admitted")
				}
			}
		})
	}
}

func TestContainerRevalidationAbsentIdentityAndPersistence(t *testing.T) {
	ctx := revalidationContext(t)
	e, a, records := revalidationUnit(t, 2)
	// The optional field must not change any old contract JSON or hash.
	type legacy struct {
		Name           string          `json:"name"`
		Implementation string          `json:"implementation"`
		Effect         ActionEffect    `json:"effect"`
		InputSchema    json.RawMessage `json:"input_schema"`
		OutputSchema   json.RawMessage `json:"output_schema"`
		Fingerprint    string          `json:"fingerprint"`
	}
	old := legacy{"fixture", "physical-v1", ActionExternalMutation, a.contract.InputSchema, a.contract.OutputSchema, ""}
	want := actionHash(old)
	old.Fingerprint = want
	current := buildActionContract(old.Name, old.Implementation, old.Effect, old.InputSchema, old.OutputSchema)
	x, _ := json.Marshal(old)
	y, _ := json.Marshal(current)
	if !bytes.Equal(x, y) || current.Fingerprint != want {
		t.Fatal("absent contract changed")
	}
	store := taskStateStore(t)
	run := &Run{ID: randomID(), Version: 1, Status: RunStatusQueued, Jobs: map[string]JobExecution{}}
	snap := Snapshot{Version: 1, Definitions: map[string]*Workflow{"workflows/main.yml": {Jobs: map[string]Job{"job": {Steps: []Step{{Revalidation: revalidationDeclaration()}}}}}}, ActionContracts: e.actionContracts}
	if err := store.Admit(ctx, run, snap); err != nil {
		t.Fatal(err)
	}
	_, loaded, err := store.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.ActionContracts, snap.ActionContracts) || !reflect.DeepEqual(loaded.Definitions, snap.Definitions) {
		t.Fatal("SQLite declaration changed")
	}
	snap.Version = 2
	snap.NativePlan = &NativePlanBinding{Version: 1, SHA256: strings.Repeat("a", 64)}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Definitions nativeSnapshotDefinitions `json:"definitions"`
	}
	if err = json.Unmarshal(raw, &wire); err != nil || len(wire.Definitions.Workflows) != 1 {
		t.Fatal("native compact workflow table was not encoded", err)
	}
	hydrated, err := wire.Definitions.hydrate()
	if err != nil || !reflect.DeepEqual(hydrated, snap.Definitions) {
		t.Fatal("native compact declaration hydration changed", err)
	}
	var restored Snapshot
	if err = json.Unmarshal(raw, &restored); err != nil || !reflect.DeepEqual(restored.Definitions, snap.Definitions) || !reflect.DeepEqual(restored.ActionContracts, snap.ActionContracts) {
		t.Fatal("native declaration changed", err)
	}
	changed := records[0]
	copy := *changed.Contract.Revalidation
	copy.Values = []string{"snapshot", "other"}
	changed.Contract.Revalidation = &copy
	if _, err = e.containerRevalidationEligible(changed); err == nil {
		t.Fatal("retained declaration drift accepted")
	}
}

func TestContainerRevalidationPairOrderFreshnessAndJoinedErrors(t *testing.T) {
	for _, mode := range []string{"success", "dual-failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx := revalidationContext(t)
			e, a, records := revalidationUnit(t, 2)
			binding := make(chan string, 4)
			check := make(chan string, 4)
			releaseBinding := make(chan struct{})
			releaseCheck := make(chan struct{})
			var active, maximum atomic.Int32
			a.bindings = func(ctx context.Context, ac ActionContext, _ json.RawMessage) (json.RawMessage, error) {
				n := active.Add(1)
				for prev := maximum.Load(); n > prev && !maximum.CompareAndSwap(prev, n); prev = maximum.Load() {
				}
				defer active.Add(-1)
				binding <- ac.OperationKey
				select {
				case <-releaseBinding:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return json.RawMessage(`{"resource":"fixed"}`), nil
			}
			a.validate = func(ctx context.Context, ac ActionContext, _, _ json.RawMessage, _ ActionValue) error {
				check <- ac.OperationKey
				select {
				case <-releaseCheck:
				case <-ctx.Done():
					return ctx.Err()
				}
				if mode == "dual-failure" {
					return fmt.Errorf("evidence-%s", ac.OperationKey)
				}
				return nil
			}
			done := make(chan error, 1)
			go func() { done <- e.validateContainerRevalidationFamily(ctx, "", records) }()
			awaitRevalidation(t, ctx, binding)
			awaitRevalidation(t, ctx, binding)
			select {
			case <-check:
				t.Fatal("checkpoint preceded own binding")
			default:
			}
			close(releaseBinding)
			awaitRevalidation(t, ctx, check)
			awaitRevalidation(t, ctx, check)
			select {
			case err := <-done:
				t.Fatal("barrier escaped before cleanup", err)
			default:
			}
			close(releaseCheck)
			err := awaitRevalidation(t, ctx, done)
			if mode == "dual-failure" {
				first, second := strings.Index(fmt.Sprint(err), "evidence-0"), strings.Index(fmt.Sprint(err), "evidence-1")
				if !errors.Is(err, ErrActionIntegrity) || first < 0 || second < 0 || first >= second {
					t.Fatal("unstable failures", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(e.Slots) != 0 || maximum.Load() != 2 || active.Load() != 0 {
				t.Fatal("capacity/overlap leak")
			}
			if mode == "success" {
				if err = e.validateContainerRevalidationFamily(ctx, "", records); err != nil {
					t.Fatal(err)
				}
				if len(binding) != 2 || len(check) != 2 {
					t.Fatal("observations reused")
				}
			}
		})
	}
	// Preserve independent cleanup classification alongside interruption.
	_, _, records := revalidationUnit(t, 2)
	err := errors.Join(retainedActionFailure(records[0], context.DeadlineExceeded), retainedActionFailure(records[1], process.ErrCleanup))
	if contextfailure.InterruptionOnly(err) || !errors.Is(err, ErrActionIntegrity) || !errors.Is(err, process.ErrCleanup) {
		t.Fatal("cleanup cause hidden", err)
	}
}

func TestContainerRevalidationCapacityFallbackAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		name             string
		capacity         int
		borrow, saturate bool
	}{
		{"one", 1, false, false}, {"spare", 2, false, false}, {"borrowed-one", 1, true, false}, {"borrowed-spare", 2, true, false}, {"saturated", 2, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := revalidationContext(t)
			e, _, _ := revalidationUnit(t, tc.capacity)
			e.Capacity = &Capacity{Slots: e.Slots}
			var scope *jobContainerScope
			if tc.borrow {
				scope = &jobContainerScope{held: true, slots: e.Slots, implementation: &ContainerImplementation{}}
				e.Slots <- struct{}{}
				ctx = context.WithValue(ctx, jobContainerKey{}, scope)
			}
			if tc.saturate {
				e.Slots <- struct{}{}
			}
			before := len(e.Slots)
			_, release, parallel, err := e.reserveContainerRevalidation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.capacity > 1 && !tc.saturate
			if parallel != want {
				t.Fatal("parallel", parallel, want)
			}
			if parallel {
				if len(e.Slots) != 2 {
					t.Fatal("missing independent credit")
				}
				release()
			}
			if len(e.Slots) != before || scope != nil && !scope.held {
				t.Fatal("borrowed/owned slot changed")
			}
		})
	}
	ctx := revalidationContext(t)
	e, _, _ := revalidationUnit(t, 1)
	e.Slots <- struct{}{}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := e.reserveContainerRevalidation(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	e.Capacity = &Capacity{Slots: make(chan struct{}, 1)}
	if _, _, _, err := e.reserveContainerRevalidation(ctx); err == nil {
		t.Fatal("mismatched capacity admitted")
	}
}

func TestContainerRevalidationSelectionAndSerialBoundaries(t *testing.T) {
	for _, mode := range []string{"go", "custom", "value", "incomplete", "intervening", "singleton", "latest", "binding-drift"} {
		t.Run(mode, func(t *testing.T) {
			ctx := revalidationContext(t)
			e, a, records := revalidationUnit(t, 2)
			var mu sync.Mutex
			var calls []string
			a.bindings = func(_ context.Context, ac ActionContext, _ json.RawMessage) (json.RawMessage, error) {
				mu.Lock()
				calls = append(calls, ac.OperationKey+"/bindings")
				mu.Unlock()
				return json.RawMessage(`{"resource":"fixed"}`), nil
			}
			a.validate = func(_ context.Context, ac ActionContext, _, _ json.RawMessage, _ ActionValue) error {
				mu.Lock()
				calls = append(calls, ac.OperationKey+"/checkpoint")
				mu.Unlock()
				return nil
			}
			switch mode {
			case "go", "custom":
				a.revalidation = nil
			case "value":
				records[0].Input = json.RawMessage(`{"operation":"claim"}`)
				records[0].InputFingerprint = actionHash(records[0].Input)
			case "incomplete":
				records[0].State = "admitted"
			case "intervening":
				middle := records[0]
				middle.Context.OperationKey = "middle"
				middle.State = "admitted"
				records = append(records[:1], append([]ActionAttempt{middle}, records[1:]...)...)
			case "singleton":
				records = records[:1]
			case "latest":
				older := records[0]
				older.InputFingerprint = "bad"
				records = append([]ActionAttempt{older}, records...)
			case "binding-drift":
				records[0].BindingsFingerprint = "bad"
			}
			err := e.validateContainerRevalidationFamily(ctx, "", records)
			if mode == "binding-drift" {
				if !errors.Is(err, ErrActionIntegrity) || len(calls) != 0 {
					t.Fatal("drift executed", err, calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode != "latest" {
				for i, call := range calls {
					if strings.HasSuffix(call, "/checkpoint") && (i == 0 || calls[i-1] != strings.TrimSuffix(call, "/checkpoint")+"/bindings") {
						t.Fatal("serial boundary crossed", calls)
					}
				}
			}
			if len(e.Slots) != 0 {
				t.Fatal("capacity leaked")
			}
		})
	}
}

func TestContainerRevalidationCanceledSetupWaiter(t *testing.T) {
	ctx := revalidationContext(t)
	_, a, records := revalidationUnit(t, 2)
	for i := 0; i < 50; i++ {
		func() {
			worker, cancel := context.WithCancel(ctx)
			setup := make(chan struct{}, 1)
			setup <- struct{}{}
			var release sync.Once
			unlock := func() { release.Do(func() { <-setup }) }
			finished := make(chan struct{})
			defer func() {
				cancel()
				unlock()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Error("setup waiter did not join")
				}
			}()
			permit := &containerRevalidationPermit{descriptor: a.revalidation, action: records[0].Context, setup: setup, cancel: cancel}
			worker = context.WithValue(worker, containerRevalidationKey{}, permit)
			done := make(chan error, 1)
			go func() {
				defer close(finished)
				credit, err := beginContainerRevalidation(worker, a.revalidation.implementation, records[0].Context, "bindings")
				if credit != nil {
					credit.unlock()
				}
				done <- err
			}()
			cancel()
			if err := awaitRevalidation(t, ctx, done); !errors.Is(err, context.Canceled) {
				t.Fatal("canceled waiter admitted", err)
			}
			if len(setup) != 1 {
				t.Fatal("waiter released coordinator-owned setup lock")
			}
			unlock()
		}()
	}
}

func TestContainerRevalidationPrecheckFailureOrderAndPhaseStops(t *testing.T) {
	for _, mode := range []string{"retained", "bindings", "output", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			ctx := revalidationContext(t)
			e, a, records := revalidationUnit(t, 2)
			var checkpoints atomic.Int32
			a.validate = func(context.Context, ActionContext, json.RawMessage, json.RawMessage, ActionValue) error {
				checkpoints.Add(1)
				return errors.New("checkpoint drift")
			}
			switch mode {
			case "retained":
				for i := range records {
					records[i].BindingsFingerprint = "bad"
				}
			case "bindings":
				a.bindings = func(context.Context, ActionContext, json.RawMessage) (json.RawMessage, error) {
					return json.RawMessage(`{"resource":"changed"}`), nil
				}
			case "output":
				for i := range records {
					records[i].Result.Output = json.RawMessage(`[]`)
				}
			}
			err := e.validateContainerRevalidationFamily(ctx, "", records)
			if !errors.Is(err, ErrActionIntegrity) {
				t.Fatal("failure released barrier", err)
			}
			if mode == "retained" && !strings.Contains(err.Error(), "step 0") {
				t.Fatal("precheck failure order changed", err)
			}
			if mode != "checkpoint" && checkpoints.Load() != 0 {
				t.Fatal("checkpoint followed invalid binding/output")
			}
			if mode == "checkpoint" && checkpoints.Load() != 2 {
				t.Fatal("ordinary failure canceled healthy peer")
			}
			if len(e.Slots) != 0 {
				t.Fatal("failed validation leaked capacity")
			}
		})
	}
}

func TestContainerRevalidationSaturatedJobsDoNotWaitForSpare(t *testing.T) {
	ctx := revalidationContext(t)
	e, _, _ := revalidationUnit(t, 2)
	e.Capacity = &Capacity{Slots: e.Slots}
	for range 2 {
		e.Slots <- struct{}{}
	}
	done := make(chan error, 2)
	for range 2 {
		scope := &jobContainerScope{held: true, implementation: &ContainerImplementation{}, slots: e.Slots}
		job := context.WithValue(ctx, jobContainerKey{}, scope)
		go func() {
			_, release, parallel, err := e.reserveContainerRevalidation(job)
			if release != nil {
				release()
			}
			if parallel && err == nil {
				err = errors.New("saturated job acquired spare")
			}
			done <- err
		}()
	}
	for range 2 {
		if err := awaitRevalidation(t, ctx, done); err != nil {
			t.Fatal(err)
		}
	}
	if len(e.Slots) != 2 {
		t.Fatal("borrowed job credits released")
	}
}
