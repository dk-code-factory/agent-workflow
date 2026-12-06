package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

const nativeContinuationQuery = `{"operation":"get_current_native_continuation_v1"}`
const nativeContinuationParent = `jobs:
  seed:
    container: {files: [helpers/]}
    outputs: {plan: '${{ steps.seed.outputs.plan }}'}
    steps:
      - id: seed
        argv: [python3, -B, /actions/helpers/action.py, seed]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
        input: {}
  native:
    needs: seed
    uses: workflows/child.yml
    with: {plan: '${{ needs.seed.outputs.plan }}', claim: opaque-claim, publication: '', turns: 5}
  checklist:
    needs: native
    uses: workflows/child.yml
    repeat: {max-attempts: 3, until: '${{ iteration.number == 3 }}'}
    with:
      mode: checklist
      plan: opaque-plan
      claim: opaque-claim
      publication: ''
      turns: 5
      agent: ${{ needs.native.outputs.agent }}
      round: ${{ iteration.number }}
`
const nativeContinuationChild = `on:
  workflow_call:
    inputs:
      plan: {type: string, required: true}
      claim: {type: string, required: true}
      publication: {type: string, default: ''}
      mode: {type: string, default: initial}
      agent: {type: string, default: ''}
      round: {type: number, default: 0}
      turns: {type: number, default: 5}
    outputs:
      agent: {value: '${{ jobs.accept.outputs.agent }}'}
step-definitions:
  retained-helper:
    parameters:
      operation: {type: string, required: true}
      payload: {type: object, required: true}
    step:
      argv: [python3, -B, /actions/helpers/action.py, '${{ parameters.operation }}']
      protocol: action-v1
      effect: external_mutation
      input-schema: {type: object}
      output-schema: {type: object}
      input: ${{ parameters.payload }}
jobs:
  prepare:
    if: ${{ inputs.mode == 'checklist' }}
    container: {files: [helpers/]}
    outputs:
      prompt: ${{ steps.check.outputs.prompt }}
      input: ${{ steps.check.outputs.task_input }}
    steps:
      - id: check
        use-definition: retained-helper
        with:
          operation: check_prepare
          payload:
            plan: ${{ inputs.plan }}
            claim: ${{ inputs.claim }}
            agent: ${{ inputs.agent }}
            round: ${{ inputs.round }}
            publication: ${{ inputs.publication }}
  initial:
    if: ${{ inputs.mode == 'initial' }}
    outputs: {agent: '${{ steps.task.outputs.agent }}'}
    steps:
      - id: task
        uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: Original
          model: fixture-model
          turns: ${{ inputs.turns }}
          input: {exact: 9007199254740993}
          output: {schema: {type: object}, repair-attempts: 0}
  checklist:
    needs: prepare
    if: ${{ inputs.mode == 'checklist' }}
    outputs: {agent: '${{ steps.task.outputs.agent }}'}
    steps:
      - id: task
        uses: agent/run
        with:
          agent: ${{ inputs.agent }}
          turns: ${{ inputs.turns }}
          prompt: ${{ needs.prepare.outputs.prompt }}
          input: ${{ needs.prepare.outputs.input }}
          output: {schema: {type: object}, repair-attempts: 0}
  accept:
    needs: [initial, checklist]
    if: 'true'
    container: {files: [helpers/]}
    outputs: {agent: '${{ steps.accept.outputs.agent }}'}
    steps:
      - id: accept
        argv: [python3, -B, /actions/helpers/action.py, accept]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
        input: {}
`

type nativeContinuationBoundary struct {
	boundCommandBoundary
	executor *Executor
	inspect  func(context.Context, *taskStateService, ActionContext) error
	calls    int
}

func (b *nativeContinuationBoundary) RunContainerAction(ctx context.Context, request ContainerActionRequest) (ContainerActionResponse, error) {
	valid := true
	out := ContainerActionResponse{Protocol: ContainerActionV1, Phase: request.Phase, Capabilities: []string{"bindings", "execute", "validate_checkpoint", "reconcile"}, ReadOnlyPhases: []string{"bindings", "validate_checkpoint", "reconcile"}, Bindings: json.RawMessage(`{}`), Valid: &valid}
	if request.Phase == "execute" {
		if request.Context.JobID == "seed" {
			out.Result = ActionValue{Output: json.RawMessage(`{"plan":"opaque-plan"}`)}
			return out, nil
		}
		if request.Context.JobID == "accept" {
			attempts, err := invocationStore(b.executor.Store).Attempts(ctx, request.Context.RunID)
			if err != nil {
				return out, err
			}
			agent := ""
			for _, attempt := range attempts {
				if attempt.AgentTask != nil {
					if agent != "" {
						return out, fmt.Errorf("ambiguous fixture acceptance")
					}
					agent = attempt.AgentTask.Reference
				}
			}
			raw, err := json.Marshal(map[string]any{"agent": agent})
			out.Result = ActionValue{Output: raw}
			return out, err
		}
		s, err := b.executor.newTaskStateService(ctx)
		if err != nil {
			return out, err
		}
		defer s.close()
		b.calls++
		if err = b.inspect(ctx, s, request.Context); err != nil {
			return out, err
		}
		out.Result = ActionValue{Output: json.RawMessage(`{"prompt":"Check the previous report","task_input":{"exact":9007199254740993}}`)}
	}
	if request.Phase == "reconcile" {
		out.Outcome = "unknown"
	}
	return out, nil
}

func nativeContinuationFixture(t *testing.T, inspect func(context.Context, *taskStateService, ActionContext) error, children ...string) (*Executor, *SQLiteStore, *nativeContinuationBoundary, RunRequest) {
	t.Helper()
	return nativeContinuationFixtureOwned(t, inspect, nil, children...)
}

func nativeContinuationFixtureOwned(t *testing.T, inspect func(context.Context, *taskStateService, ActionContext) error, owner func(context.CancelFunc, <-chan struct{}), children ...string) (*Executor, *SQLiteStore, *nativeContinuationBoundary, RunRequest) {
	t.Helper()
	child := nativeContinuationChild
	if len(children) == 1 {
		child = children[0]
	}
	e, store, engine, _, req := nativeDependencyFixtureOwned(t, nativeContinuationParent, func(context.Context, *taskStateService, ActionContext) error { return nil }, owner, "name: reviewer\ndescription: Review\ninstructions: Inspect captured assignment\nmodel: captured\n")
	// This is the actual parent's reusable source, package and admitted closure.
	// Only low-level provider replies and the container boundary are scripted.
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte(child)}})
		entries := []AssetInput{}
		paths := []string{}
		for _, source := range record.Sources {
			entries = append(entries, source.Input)
			paths = append(paths, source.Input.Path)
		}
		bundle, _, _, err := describeAssetSource(t.Context(), entries)
		if err != nil {
			t.Fatal(err)
		}
		binding := req.Package.Binding
		binding.Digest = bundle.ID
		req.Package = &PackageSource{Binding: binding, Entries: entries}
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: binding, Paths: paths}
	})
	e.Agents = &nativeDependencyOccurrenceEngine{engine}
	controls, _, _, err := engine.NativePlanControls(t.Context(), req.NativePlan.Capture, req.NativePlan.Engine)
	if err != nil {
		t.Fatal("fixture controls", err)
	}
	if _, _, err = req.NativePlan.Capture.executionInspection(t.Context(), req.Ref); err != nil {
		p, pe := req.NativePlan.Capture.Inspect(t.Context(), req.Ref)
		t.Fatalf("fixture inspection %v plan=%+v cause=%v", err, p, pe)
	}
	if _, err = (&Executor{}).loadCaptured(t.Context(), req.NativePlan.Capture, req.Ref, controls.Task, controls.Output); err != nil {
		t.Fatal("fixture admitted source", err)
	}
	if _, _, err = req.NativePlan.Capture.executionProjection(t.Context(), req.Ref, "fixture-shape", controls); err != nil {
		t.Fatal("fixture captured projection", err)
	}
	boundary := &nativeContinuationBoundary{executor: e, inspect: inspect}
	e.Boundary = boundary
	return e, store, boundary, req
}

func continuationRPC(ctx context.Context, s *taskStateService, ac ActionContext) (*HelperNativeContinuationEvidence, error) {
	cap, revoke, err := s.capability(ctx, "execute", ac)
	if err != nil {
		return nil, err
	}
	defer revoke()
	code, raw, err := nativeDependencyRPC(ctx, s, cap.Token, nativeContinuationQuery)
	if err != nil || code != http.StatusOK {
		return nil, fmt.Errorf("continuation HTTP %d %s: %v", code, raw, err)
	}
	var out HelperNativeContinuationEvidence
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func TestHelperNativeContinuationActualRepeatCurrentBudget(t *testing.T) {
	observations := []*HelperNativeContinuationEvidence{}
	e, _, boundary, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		out, err := continuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		observations = append(observations, out)
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded {
		t.Fatalf("actual reusable repeat: status=%v error=%v observations=%d", run, err, len(observations))
	}
	if boundary.calls != 3 || len(observations) != 3 {
		t.Fatal("missing actual repeated helpers", boundary.calls, len(observations))
	}
	for index, out := range observations {
		if out.Version != 1 || out.Kind != "helper-native-continuation-v1" || out.ExecutionAuthority != "none" || out.Worker.RemainingTurns != 4-index || out.Worker.TaskTurns != 5 || out.Worker.Status != "idle" || out.Latest.Sequence != index+1 || out.Original.Sequence != 1 || len(out.Messages) != index+1 || out.Usage.Invocations != index+1 || out.Usage.Complete || out.Usage.InputTokens != nil || out.Original != observations[0].Original || out.DefinitionIdentity != observations[0].DefinitionIdentity || out.SessionFingerprint != observations[0].SessionFingerprint || out.CurrentRun.OriginalAction.JobID != "prepare" || out.Continuation.JobID != "checklist" || out.Producer.JobID != "initial" {
			t.Fatalf("wrong current bounded worker observation %d: %+v", index, out)
		}
		if out.Parent.Iteration != index+1 || out.Parent.JobID != "checklist" || out.OutputContractSHA256 != out.Original.OutputSHA256 || out.Original.InputSHA256 != helperNativeSHA(append([]byte("helper-native-dependency-task-input-v2\x00"), []byte(`{"exact":9007199254740993}`)...)) || out.Original.StructuredSHA256 != helperNativeSHA([]byte(`{"original":true}`)) {
			t.Fatalf("original source/digest domains drifted: %+v", out)
		}
	}
}
