package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

type envelopeExecutionEngine struct {
	boundExecutionEngine
	target   *nativeTaskFixture
	imminent atomic.Int64
}

func (r *envelopeExecutionEngine) RunAgent(ctx context.Context, request AgentRequest) (map[string]any, error) {
	return r.target.RunAgent(ctx, request)
}
func (r *envelopeExecutionEngine) NativePlanControls(ctx context.Context, c *NativePlanCapture, raw json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	controls, roles, policy, err := r.boundExecutionEngine.NativePlanControls(ctx, c, raw)
	controls.Occurrence = func(request AgentRequest) (AgentRequest, error) {
		r.imminent.Add(1)
		if request.Model != "captured" || request.Turns != 3 || !JSONValuesEqual(request.Input, map[string]any{"exact": json.Number("9007199254740993")}) {
			return request, errors.New("imminent controls rejected")
		}
		return request, nil
	}
	return controls, roles, policy, err
}
func (r *envelopeExecutionEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	controls, _, _, err := r.NativePlanControls(ctx, c, raw)
	if err != nil || run.NativePlanSHA != r.source || snap.NativePlan == nil || snap.NativePlan.SHA256 != r.source {
		return nativePlanInvalid()
	}
	return c.VerifyEnvelopeSnapshot(ctx, "workflows/main.yml", run, snap, controls)
}
func (r *envelopeExecutionEngine) VerifyNativePlanAdmission(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	controls, _, _, err := r.NativePlanControls(ctx, c, raw)
	if err != nil || run.NativePlanSHA != r.source || snap.NativePlan == nil || snap.NativePlan.SHA256 != r.source {
		return nativePlanInvalid()
	}
	projection, err := c.PrepareEnvelopeSnapshotVerification(ctx, "workflows/main.yml", run.OriginID, controls)
	if err != nil {
		return err
	}
	return projection.VerifyAdmission(ctx, run, snap)
}
func (b *boundCommandBoundary) NativePlanBoundaryIdentity() string {
	return "deterministic-command-fixture-v1"
}

func envelopeBoundFixture(t *testing.T, source, child string, owners ...func(context.CancelFunc, <-chan struct{})) (*Executor, *SQLiteStore, *envelopeExecutionEngine, *boundCommandBoundary, RunRequest) {
	t.Helper()
	root := t.TempDir()
	sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte(source)}}}
	if child != "" {
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte(child)}})
	}
	sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer.yaml", Mode: 0644, Data: []byte("name: reviewer\ndescription: Review\ninstructions: Inspect captured assignment\n")}})
	selection := NativePlanSelection{Classification: "nonsecret", Workspace: root, Inputs: map[string]any{}, Envelope: &NativePlanEnvelope{Version: 1, BoundaryIdentity: "deterministic-command-fixture-v1"}}
	capture, err := CaptureNativePlan(t.Context(), sources, selection)
	if err != nil {
		t.Fatal(err)
	}
	target := &nativeTaskFixture{respond: func(request SessionRequest) (map[string]any, error) { return map[string]any{"text": "done"}, nil }}
	engine := &envelopeExecutionEngine{boundExecutionEngine: boundExecutionEngine{source: capture.Record().Identity}, target: target}
	store := retainedAssetStore(t)
	boundary := &boundCommandBoundary{}
	slots := make(chan struct{}, 4)
	workers := &WorkerManager{Store: store, Slots: slots, Factory: func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return target, []string{}, nil, nil
	}}
	if err := workers.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); workers.Serve(ctx) }()
	for _, owner := range owners {
		owner(cancel, done)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("worker fixture did not stop within 5 seconds after cancellation")
		}
	})
	executor := &Executor{WorkspaceDir: root, Store: store, Agents: engine, Workers: workers, Boundary: boundary, Slots: slots, MaxParallel: 4, BeforeFinalize: workers.StopRun}
	bound := &NativePlanExecution{ExpectedIdentity: engine.source, Entry: "workflows/main.yml", Capture: capture, Engine: json.RawMessage(`{"fixture":"actual-boundary"}`)}
	return executor, store, engine, boundary, RunRequest{NativePlan: bound, Ref: bound.Entry, Inputs: selection.Inputs}
}

const parameterizedNativeSource = `jobs:
  work:
    steps:
      - id: prepare
        run: forbidden-live-command
        shell: sh
      - id: native
        if: 'true'
        uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: Inspect
          input: {exact: 9007199254740993}
          model: ${{ steps.prepare.outputs.stdout }}
          turns: 3
`

func TestNativeEnvelopeAdmitsActualPendingOccurrenceAndRetainsWitness(t *testing.T) {
	for _, mode := range []string{"run", "prepare-resume"} {
		t.Run(mode, func(t *testing.T) {
			e, store, engine, boundary, req := envelopeBoundFixture(t, parameterizedNativeSource, "")
			plan, err := req.NativePlan.Capture.Inspect(t.Context(), req.Ref)
			if err != nil || len(plan.Tasks) != 1 || !plan.Tasks[0].Pending || len(plan.Boundaries) != 1 {
				t.Fatal(plan, err)
			}
			var run *Run
			if mode == "run" {
				run, err = e.Run(t.Context(), req)
			} else {
				run, err = e.Prepare(t.Context(), req)
				if err == nil {
					run, err = e.Resume(t.Context(), run.ID, nil, false)
				}
			}
			if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != 1 || engine.imminent.Load() != 1 {
				t.Fatal(run, err, boundary.calls, engine.imminent.Load())
			}
			_, snap, err := store.Load(t.Context(), run.ID)
			if err != nil || snap.NativePlan == nil || snap.NativePlan.Occurrence == nil {
				t.Fatal(err, snap.NativePlan)
			}
			bytes, err := store.readNativePlanBundle(snap.NativePlan.Occurrence)
			if err != nil || len(bytes) != 1 || !strings.Contains(string(bytes[0].Data), "snapshot_sha256") || len(bytes[0].Data) > 512 {
				t.Fatal(err)
			}
			// The independent owned witness prevents rewriting a retained control and
			// updating the ordinary snapshot's hash to make that substitution appear valid.
			original, _ := json.Marshal(snap)
			snap.Inputs = map[string]any{"changed": true}
			changed, _ := json.Marshal(snap)
			if _, err = store.db.ExecContext(t.Context(), "UPDATE runs SET snapshot=? WHERE id=?", changed, run.ID); err != nil {
				t.Fatal(err)
			}
			if _, _, err = store.Load(t.Context(), run.ID); err == nil {
				t.Fatal("changed occurrence accepted")
			}
			if _, err = store.db.ExecContext(t.Context(), "UPDATE runs SET snapshot=? WHERE id=?", original, run.ID); err != nil {
				t.Fatal(err)
			}
			if _, _, err = store.Load(t.Context(), run.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeEnvelopeDynamicReusableInputsAndConditionRemainCaptured(t *testing.T) {
	root := `jobs:
  prepare:
    steps: [{id: command, run: forbidden-live-command, shell: sh}]
    outputs: {payload: '${{ steps.command.outputs }}'}
  call:
    needs: prepare
    if: 'true'
    uses: workflows/child.yml
    with: {payload: '${{ needs.prepare.outputs.payload }}'}
`
	child := `on: {workflow_call: {inputs: {payload: {type: object, required: true}}}}
jobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}
`
	e, store, _, boundary, req := envelopeBoundFixture(t, root, child)
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != 2 {
		t.Fatal(run, err, boundary.calls)
	}
	childID := reusableChildID(run.ID, "call", 1)
	_, snap, err := store.Load(t.Context(), childID)
	if err != nil || !JSONValuesEqual(snap.Inputs, map[string]any{"payload": map[string]any{"stdout": "captured"}}) || snap.NativePlan.Occurrence == nil {
		t.Fatal(err, snap.Inputs)
	}
	if err = e.VerifyNativePlan(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
}

func TestNativeEnvelopeRejectsBoundarySubstitutionBeforeEffects(t *testing.T) {
	e, _, _, boundary, req := envelopeBoundFixture(t, parameterizedNativeSource, "")
	e.WorkspaceDir = filepath.Join(e.WorkspaceDir, "different")
	if run, err := e.Run(t.Context(), req); err == nil || run != nil || boundary.calls != 0 {
		t.Fatal(run, err, boundary.calls)
	}
}

func TestNativeBoundChangedExecutorWorkspaceRejectsResumeAndRetryBeforeEffects(t *testing.T) {
	for _, envelope := range []bool{false, true} {
		for _, state := range []string{"queued", "completed", "uncertain"} {
			for _, retry := range []bool{false, true} {
				t.Run(fmt.Sprintf("envelope=%t/%s/retry=%t", envelope, state, retry), func(t *testing.T) {
					if envelope {
						e, store, envelopeEngine, boundaryFixture, envelopeReq := envelopeBoundFixture(t, "jobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}", "")
						testChangedExecutorWorkspaceRecovery(t, e, store, &envelopeEngine.boundExecutionEngine, boundaryFixture, envelopeReq, state, retry)
						return
					}
					e, store, engine, boundary, req := boundExecutionFixture(t)
					testChangedExecutorWorkspaceRecovery(t, e, store, engine, boundary, req, state, retry)
				})
			}
		}
	}
}

func testChangedExecutorWorkspaceRecovery(t *testing.T, e *Executor, store *SQLiteStore, engine *boundExecutionEngine, boundary *boundCommandBoundary, req RunRequest, state string, retry bool) {
	t.Helper()
	var run *Run
	var err error
	if state == "queued" {
		run, err = e.Prepare(t.Context(), req)
	} else {
		boundary.deny = state == "uncertain"
		run, err = e.Run(t.Context(), req)
	}
	if run == nil || (err != nil) != (state == "uncertain") {
		t.Fatal(run, err)
	}
	retained := func() string {
		t.Helper()
		var record, snapshot []byte
		var generation int64
		var owner string
		if err := store.db.QueryRowContext(t.Context(), "SELECT record,snapshot,generation,owner FROM runs WHERE id=?", run.ID).Scan(&record, &snapshot, &generation, &owner); err != nil {
			t.Fatal(err)
		}
		return string(record) + string(snapshot) + fmt.Sprint(generation) + owner
	}
	before := retained()
	preflights, secrets, effects := engine.preflights.Load(), engine.secretReads.Load(), boundary.calls
	factories := 0
	e.RoleRunner = func(json.RawMessage) (AgentRunner, error) {
		factories++
		return nil, errors.New("role factory must not run")
	}
	workspace := e.WorkspaceDir
	e.WorkspaceDir = filepath.Join(workspace, "changed")
	if resumed, err := e.Resume(t.Context(), run.ID, nil, retry); err == nil || resumed != nil {
		t.Fatal("changed executor workspace resumed", resumed, err)
	}
	if retained() != before || factories != 0 || engine.preflights.Load() != preflights || engine.secretReads.Load() != secrets || boundary.calls != effects {
		t.Fatal("rejected workspace change mutated retained identities or crossed a factory/provider/effect boundary", factories, boundary.calls)
	}
	e.WorkspaceDir = workspace
	if _, _, err := store.Load(t.Context(), run.ID); err != nil || retained() != before {
		t.Fatal("original completed/uncertain occurrence was not preserved", err)
	}
}

type unusedEnvelopeActions struct{ admission, dispatch int }

func (a *unusedEnvelopeActions) Admission(context.Context, map[string]*Workflow) (map[string]any, error) {
	a.admission++
	return nil, errors.New("unrelated host admission invoked")
}
func (a *unusedEnvelopeActions) RunAction(context.Context, ActionRequest) (map[string]any, error) {
	a.dispatch++
	return nil, errors.New("unrelated host action invoked")
}

type envelopeHelperBoundary struct {
	boundCommandBoundary
	phases []string
}

func (b *envelopeHelperBoundary) RunContainerAction(_ context.Context, request ContainerActionRequest) (ContainerActionResponse, error) {
	b.phases = append(b.phases, request.Phase)
	valid := true
	response := ContainerActionResponse{Protocol: ContainerActionV1, Phase: request.Phase, Capabilities: []string{"bindings", "execute", "validate_checkpoint", "reconcile"}, ReadOnlyPhases: []string{"bindings", "validate_checkpoint", "reconcile"}, Bindings: json.RawMessage(`{"resource":"captured-helper"}`), Valid: &valid}
	if request.Phase == "execute" {
		response.Result = ActionValue{Output: json.RawMessage(`{"result":"captured"}`), Evidence: json.RawMessage(`{"retained":true}`), Receipt: json.RawMessage(`{"operation":"fixture"}`)}
	}
	if request.Phase == "reconcile" {
		response.Outcome = "unknown"
	}
	return response, nil
}

func recaptureEnvelopeFixture(t *testing.T, req *RunRequest, engine *envelopeExecutionEngine, edit func(*NativePlanRecord)) {
	t.Helper()
	record := req.NativePlan.Capture.Record()
	edit(&record)
	capture, err := CaptureNativePlan(t.Context(), record.Sources, record.Selection)
	if err != nil {
		t.Fatal(err)
	}
	engine.source = capture.Record().Identity
	req.NativePlan = &NativePlanExecution{ExpectedIdentity: engine.source, Entry: req.Ref, Capture: capture, Engine: req.NativePlan.Engine}
	req.Inputs = record.Selection.Inputs
	req.SecretRefs = record.Selection.Envelope.SecretRefs
	req.RequestID = record.Selection.Envelope.RequestID
}

func TestNativeEnvelopeUnchangedConsumerHelperSecretReferencesAndAmbientCallbacks(t *testing.T) {
	for _, prepare := range []bool{false, true} {
		t.Run(fmt.Sprintf("prepare=%t", prepare), func(t *testing.T) {
			testNativeEnvelopeConsumerHelper(t, prepare)
		})
	}
}

func testNativeEnvelopeConsumerHelper(t *testing.T, prepare bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "clirunner", "testdata", "captured-consumer", "helper.yml"))
	if err != nil {
		t.Fatal(err)
	}
	e, store, engine, _, req := envelopeBoundFixture(t, string(data), "")
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Inputs = map[string]any{"operation": "inspect", "payload": map[string]any{"exact": json.Number("9007199254740993")}}
		record.Selection.Envelope.SecretRefs = map[string]string{"github_token": "FIXTURE_GITHUB_TOKEN_REFERENCE"}
		for _, name := range []string{"helpers/action.py", "agents/leaf.yaml"} {
			record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/" + name, Mode: 0644, Data: []byte("# captured helper asset; never executed\n")}})
		}
	})
	req.Secrets = map[string]string{"github_token": "private helper token value"}
	boundary := &envelopeHelperBoundary{}
	e.Boundary = boundary
	ambient := &unusedEnvelopeActions{}
	factories := 0
	e.Actions = ambient
	e.ActionFactory = func(json.RawMessage) (ActionRunner, error) {
		factories++
		return nil, errors.New("unrelated factory invoked")
	}
	var run *Run
	if prepare {
		run, err = e.Prepare(t.Context(), req)
		if err != nil || run == nil || len(boundary.phases) != 0 {
			t.Fatal("preparation invoked helper effects", run, err, boundary.phases)
		}
		run, err = e.Resume(t.Context(), run.ID, req.Secrets, false)
	} else {
		run, err = e.Run(t.Context(), req)
	}
	if err != nil || run == nil || run.Status != RunStatusSucceeded {
		t.Fatal(run, err)
	}
	if ambient.admission != 0 || ambient.dispatch != 0 || factories != 0 || len(boundary.phases) == 0 {
		t.Fatal(ambient, factories, boundary.phases)
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(snap)
	if strings.Contains(string(encoded), req.Secrets["github_token"]) || snap.SecretRefs["github_token"] != "FIXTURE_GITHUB_TOKEN_REFERENCE" || len(snap.ActionContracts) != 1 {
		t.Fatal("helper secrets/contracts not safely bound", string(encoded))
	}
	before := len(boundary.phases)
	if _, err = e.Resume(t.Context(), run.ID, req.Secrets, false); err != nil {
		t.Fatal(err)
	}
	if ambient.admission != 0 || ambient.dispatch != 0 || factories != 0 {
		t.Fatal("ambient callbacks activated during resume")
	}
	for _, phase := range boundary.phases[before:] {
		if phase == "execute" {
			t.Fatal("completed helper replayed")
		}
	}
}

func TestNativeEnvelopeRegisteredActionManifestAndRecovery(t *testing.T) {
	var calls atomic.Int32
	e, store, engine, _, req := envelopeBoundFixture(t, actionSource, "")
	registerTestAction(t, e, readSpec(&calls))
	contract := e.ApplicationActions.freeze()["capture"].contract
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Envelope.ApplicationActions = map[string]ActionContract{"capture": contract}
	})
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || calls.Load() != 1 {
		t.Fatal(run, err, calls.Load())
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil || !JSONValuesEqual(snap.ActionContracts["capture"], contract) {
		t.Fatal(err)
	}
	if _, err = e.Resume(t.Context(), run.ID, nil, false); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
	replacement := readSpec(&calls)
	replacement.Implementation = "changed-v2"
	registerTestAction(t, e, replacement)
	if _, err = e.Resume(t.Context(), run.ID, nil, false); err == nil || calls.Load() != 1 {
		t.Fatal("changed application implementation activated", err, calls.Load())
	}
}

func TestNativeEnvelopeOrderedItemsAreIndependentlyAdmitted(t *testing.T) {
	root := `jobs:
  call:
    uses: workflows/child.yml
    for-each: {items: [{id: first}, {id: second}], key: '${{ item.id }}'}
    with: {payload: '${{ item }}'}
`
	child := `on: {workflow_call: {inputs: {payload: {type: object, required: true}}}}
jobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}
`
	e, store, _, boundary, req := envelopeBoundFixture(t, root, child)
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != 2 {
		t.Fatal(run, err, boundary.calls)
	}
	plan, err := store.IterationPlan(t.Context(), run.ID, "call")
	if err != nil || len(plan.Items) != 2 {
		t.Fatal(plan, err)
	}
	for _, item := range plan.Items {
		childID := iterationChildID(run.ID, "call", item.Key, 1)
		_, snap, err := store.Load(t.Context(), childID)
		if err != nil || snap.NativePlan == nil || snap.NativePlan.Occurrence == nil || !JSONValuesEqual(snap.Inputs, item.Inputs) {
			t.Fatal(childID, err, snap.Inputs)
		}
	}
	if _, err = e.Resume(t.Context(), run.ID, nil, false); err != nil || boundary.calls != 2 {
		t.Fatal(err, boundary.calls)
	}
}

func TestNativeEnvelopePackageRequestIdentitySurvivesResume(t *testing.T) {
	e, store, engine, _, req := envelopeBoundFixture(t, "jobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}", "")
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		entries := make([]AssetInput, len(record.Sources))
		paths := make([]string, len(entries))
		for i, source := range record.Sources {
			entries[i] = source.Input
			paths[i] = source.Input.Path
		}
		bundle, _, _, err := describeAssetSource(t.Context(), entries)
		if err != nil {
			t.Fatal(err)
		}
		record.Selection.Envelope.RequestID = "captured-package-request"
		record.Selection.Envelope.Package = &NativePlanPackage{Paths: paths, Binding: PackageBinding{Version: 1, Name: "fixture", PackageVersion: "1", EngineVersion: "1", Skill: "capture", Workflow: req.Ref, Digest: bundle.ID, Dispatch: &DispatchProvenance{Version: 1, RequestID: record.Selection.Envelope.RequestID, RequestDigest: strings.Repeat("a", 64), WorkspaceDigest: strings.Repeat("b", 64), SourceDigest: strings.Repeat("c", 64), HostDigest: strings.Repeat("d", 64), Skill: "capture"}}}
	})
	run, err := e.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Resume(t.Context(), run.ID, nil, false); err != nil {
		t.Fatal(err)
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil || snap.RequestID != req.RequestID || snap.Hashes[DispatchSnapshotHashKey] == "" || snap.Package == nil || snap.Package.Assets == nil || !SamePackage(snap.Package, &req.NativePlan.Capture.selection.Envelope.Package.Binding) {
		t.Fatal(err, snap.Package)
	}
	req.RequestID = "changed-request"
	if run, err = e.Prepare(t.Context(), req); err == nil || run != nil {
		t.Fatal("request substituted", run, err)
	}
}

func TestNativeEnvelopeDurableInputContinuationPreservesOccurrence(t *testing.T) {
	source := `jobs:
  work:
    steps:
      - {id: before, run: forbidden-live-command, shell: sh}
      - {id: question, uses: input/wait, with: {prompt: Choose, evidence-id: captured-v1, payload: {choices: [a,b]}}}
      - {id: after, argv: [echo, '${{ steps.question.outputs.answer }}']}
`
	e, store, _, boundary, req := envelopeBoundFixture(t, source, "")
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusWaiting || boundary.calls != 1 {
		t.Fatal(run, err, boundary.calls)
	}
	_, before, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	gate := inputGate(t, store, run.ID)
	answerGate(t, store, gate)
	if err = store.QueueInputContinuations(t.Context(), 128); err != nil {
		t.Fatal(err)
	}
	done, err := e.Resume(t.Context(), run.ID, nil, false)
	if err != nil || done == nil || done.Status != RunStatusSucceeded || boundary.calls != 2 {
		t.Fatal(done, err, boundary.calls)
	}
	_, after, err := store.Load(t.Context(), run.ID)
	if err != nil || !JSONValuesEqual(before.NativePlan.Occurrence, after.NativePlan.Occurrence) {
		t.Fatal("continuation replaced original admission witness", err)
	}
	if inputGate(t, store, run.ID).State != "consumed" {
		t.Fatal("answer was not consumed")
	}
}

func TestNativeEnvelopeChangedEngineRejectsRetryWithoutEffects(t *testing.T) {
	e, store, engine, boundary, req := envelopeBoundFixture(t, "jobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}", "")
	boundary.deny = true
	run, err := e.Run(t.Context(), req)
	if err == nil || run == nil || boundary.calls != 1 {
		t.Fatal(run, err, boundary.calls)
	}
	var retained []byte
	if err = store.db.QueryRowContext(t.Context(), "SELECT snapshot FROM runs WHERE id=?", run.ID).Scan(&retained); err != nil {
		t.Fatal(err)
	}
	engine.denied = true
	if _, err = e.Resume(t.Context(), run.ID, nil, true); err == nil || boundary.calls != 1 {
		t.Fatal("changed controls admitted an uncertain retry", err, boundary.calls)
	}
	var after []byte
	if err = store.db.QueryRowContext(t.Context(), "SELECT snapshot FROM runs WHERE id=?", run.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if string(retained) != string(after) {
		t.Fatal("rejected retry changed original occurrence")
	}
	engine.denied = false
	if _, _, err = store.Load(t.Context(), run.ID); err != nil {
		t.Fatal("original uncertain occurrence lost", err)
	}
}

// Ordered admission and snapshots retain the same resolved inputs, including
// defaults and a call with no with/input fields.
func TestNativeEnvelopeOrderedChildInputMaterialization(t *testing.T) {
	for _, test := range []struct {
		name, declaration, with string
		want                    map[string]any
	}{
		{name: "empty", declaration: "{}", want: map[string]any{}},
		{name: "default", declaration: "{inputs: {label: {type: string, default: retained}}}", want: map[string]any{"label": "retained"}},
		{name: "explicit", declaration: "{inputs: {label: {type: string, default: retained}}}", with: "    with: {label: explicit}\n", want: map[string]any{"label": "explicit"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := "jobs:\n  calls:\n    uses: workflows/child.yml\n" + test.with + "    for-each: {items: [one, two], key: '${{ item }}', concurrency: 1}\n"
			child := "on: {workflow_call: " + test.declaration + "}\njobs: {work: {steps: [{id: command, run: never-live, shell: sh}]}}\n"
			e, store, _, boundary, request := envelopeBoundFixture(t, source, child)
			run, err := e.Run(t.Context(), request)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != 2 {
				t.Fatal("typed child call failed", run, err, boundary.calls)
			}
			for _, item := range run.Jobs["calls"].Items {
				_, snap, err := store.Load(t.Context(), item.ChildID)
				if err != nil || !(len(snap.Inputs) == 0 && len(test.want) == 0 || JSONValuesEqual(snap.Inputs, test.want)) {
					t.Fatal("child inputs differ from original call materialization", snap.Inputs, err)
				}
			}
			before := boundary.calls
			recovered, err := e.Resume(t.Context(), run.ID, nil, false)
			if err != nil || recovered.Status != RunStatusSucceeded || boundary.calls != before {
				t.Fatal("completed typed calls replayed", recovered, err, boundary.calls)
			}
		})
	}
}
