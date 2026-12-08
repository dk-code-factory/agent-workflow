package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const selectedContinuationQuery = `{"operation":"get_current_selected_native_continuation_v1"}`

// A subsequent SCRIPTED turn keeps the original selected session and receipt.
// It does not invent another consumption or permit for the original child.
type selectedContinuationSession struct{ *selectedDependencySession }

func (r *selectedContinuationSession) UsageProvider(role, model string) (string, string) {
	if r.child != nil {
		return "claude-sdk", "claude-sonnet-4-6"
	}
	return r.selectedDependencySession.UsageProvider(role, model)
}

func (r *selectedContinuationSession) RunTurn(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	if req.SkillEvidence != nil && len(req.SkillEvidence.Observations) > 0 {
		if err := req.SkillEvidence.Continuation(req.Skill, req.SkillEvidence.Observations[0].SessionID); err != nil {
			return SessionResult{}, err
		}
		result := SessionResult{SessionID: req.SkillEvidence.Observations[0].SessionID, Status: RunStatusSucceeded, Outputs: map[string]any{"structured": map[string]any{"original": true}}}
		if len(req.Skill.Children) != 0 {
			// This new parent turn settles its own SCRIPTED accounting without
			// replaying a permit or original child terminal observation.
			update := childUsage(96, 18, 0.000558)
			update.SessionID = result.SessionID
			result.Outputs["session_id"] = result.SessionID
			result.Outputs["provider"], result.Outputs["model"] = update.Provider, update.Model
			result.Outputs["usage"], result.Outputs["cost_usd"] = update.Usage, update.CostUSD
			result.Outputs["usage_counter_basis"] = update.CounterBasis
		}
		return result, ctx.Err()
	}
	return r.selectedDependencySession.RunTurn(ctx, req, emit)
}

type selectedContinuationBoundary struct {
	*nativeContinuationBoundary
	observe func(context.Context, *taskStateService, ActionContext) error
}

func (b *selectedContinuationBoundary) RunContainerAction(ctx context.Context, req ContainerActionRequest) (ContainerActionResponse, error) {
	if req.Phase == "execute" && req.Context.JobID == "accept" {
		var input map[string]any
		if json.Unmarshal(req.Input, &input) == nil && input["mode"] == "checklist" {
			s, err := b.executor.newTaskStateService(ctx)
			if err != nil {
				return ContainerActionResponse{}, err
			}
			defer s.close()
			if err = b.observe(ctx, s, req.Context); err != nil {
				return ContainerActionResponse{}, err
			}
		}
	}
	return b.nativeContinuationBoundary.RunContainerAction(ctx, req)
}
func selectedContinuationFixture(t *testing.T, profile string, observe func(context.Context, *taskStateService, ActionContext) error, turnLimit ...int) (*Executor, *SQLiteStore, *selectedDependencyEngine, RunRequest) {
	t.Helper()
	e, store, engine, req := selectedDependencyFixture(t, profile, func(context.Context, *taskStateService, ActionContext) error { return nil })
	parent := "on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}\n" + nativeContinuationParent
	parent = strings.Replace(parent, "publication: '', turns: 5}", "publication: '', turns: 5, selected: '${{ inputs.selected }}'}", 1)
	parent = strings.Replace(parent, "      round: ${{ iteration.number }}", "      round: ${{ iteration.number }}\n      selected: ${{ inputs.selected }}", 1)
	if len(turnLimit) != 0 {
		if len(turnLimit) != 1 || turnLimit[0] < 1 {
			t.Fatal("invalid scripted turn limit")
		}
		parent = strings.ReplaceAll(parent, "turns: 5", fmt.Sprint("turns: ", turnLimit[0]))
	}
	child := strings.Replace(nativeContinuationChild, "    inputs:\n", "    inputs:\n      selected: {type: skill, required: true}\n", 1)
	child = strings.Replace(child, "      selected: {type: skill, required: true}", "      selected: {type: skill, required: true}\n      definition: {type: string, default: review}", 1)
	child = strings.Replace(child, "agent: reviewer.yaml", "agent: {select: '${{ inputs.definition }}', definitions: {review: reviewer.yaml}}", 1)
	skill := "skill: {input: selected, evidence: {invocation: required}}"
	model := "captured"
	if strings.Contains(profile, "one-read-child") {
		_, _, f := childLedgerFixture(t, "selected-child")
		skill = fmt.Sprintf("skill: {input: selected, resources: [reference.txt], children: [{name: review, prompt: %q, description: %q, tools: [Read], resources: [reference.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}], evidence: {invocation: required, children: [review]}}", f.Prompt, f.Description)
		model = "claude-sonnet-4-6"
	}
	child = strings.Replace(child, "          prompt: Original", "          "+skill+"\n          prompt: Original", 1)
	child = strings.Replace(child, "model: fixture-model", "model: "+model, 1)
	child = strings.Replace(child, "/actions/helpers/action.py, accept]", "/actions/helpers/action.py, native_accept]", 1)
	child = strings.Replace(child, "        input: {}", "        input:\n          plan: ${{ inputs.plan }}\n          claim: ${{ inputs.claim }}\n          mode: ${{ inputs.mode }}\n          round: ${{ inputs.round }}\n          publication: ${{ inputs.publication }}\n          results:\n            initial: {status: '${{ needs.initial.status }}', output: '${{ needs.initial.outputs }}'}\n            checklist: {status: '${{ needs.checklist.status }}', output: '${{ needs.checklist.outputs }}'}", 1)
	recaptureEnvelopeFixture(t, &req, engine.envelopeExecutionEngine, func(record *NativePlanRecord) {
		for i := range record.Sources {
			if record.Sources[i].Input.Path == req.Ref {
				record.Sources[i].Input.Data = []byte(parent)
			}
		}
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte(child)}})
		entries := []AssetInput{}
		paths := []string{}
		for _, s := range record.Sources {
			entries = append(entries, s.Input)
			paths = append(paths, s.Input.Path)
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
	factory := e.Workers.Factory
	e.Workers.Factory = func(ctx context.Context, run, role string, tools []string) (SessionRunner, []string, map[string]string, error) {
		r, a, v, err := factory(ctx, run, role, tools)
		if err != nil {
			return nil, a, v, err
		}
		original, ok := r.(*selectedDependencySession)
		if !ok {
			return nil, a, v, fmt.Errorf("unexpected selected fixture runtime %T", r)
		}
		return &selectedContinuationSession{original}, a, v, nil
	}
	base := &nativeContinuationBoundary{executor: e, inspect: observe}
	e.Boundary = &selectedContinuationBoundary{nativeContinuationBoundary: base, observe: observe}
	return e, store, engine, req
}
func selectedContinuationRPC(ctx context.Context, s *taskStateService, ac ActionContext) (*HelperSelectedNativeContinuationEvidence, error) {
	c, revoke, err := s.capability(ctx, "execute", ac)
	if err != nil {
		return nil, err
	}
	defer revoke()
	code, raw, err := nativeDependencyRPC(ctx, s, c.Token, selectedContinuationQuery)
	if err != nil || code != 200 {
		return nil, fmt.Errorf("selected continuation HTTP %d %s: %v", code, raw, err)
	}
	var out HelperSelectedNativeContinuationEvidence
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
func TestSelectedNativeContinuationOriginalRepeatAndAccepted(t *testing.T) {
	for _, profile := range []string{"codex-app-server@0.173.0/local-skill-no-delegation-v1", "claude-sdk@0.3.334/sonnet46-one-read-child-v1"} {
		t.Run(profile, func(t *testing.T) {
			observations := []*HelperSelectedNativeContinuationEvidence{}
			e, _, _, req := selectedContinuationFixture(t, profile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				out, err := selectedContinuationRPC(ctx, s, ac)
				if err != nil {
					return err
				}
				observations = append(observations, out)
				if ac.JobID == "prepare" {
					c, revoke, err := s.capability(ctx, "execute", ac)
					if err != nil {
						return err
					}
					defer revoke()
					code, _, err := nativeDependencyRPC(ctx, s, c.Token, nativeContinuationQuery)
					if err != nil || code == 200 {
						return fmt.Errorf("ordinary selected worker guard disappeared: %d %v", code, err)
					}
				}
				return nil
			})
			// Three continuation rounds reprove retained history on each read.
			// Give this positive path room for race-instrumented fixture I/O;
			// deadline-refusal scenarios keep their own short caller budgets.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || len(observations) != 6 {
				t.Fatalf("selected repeat: %v %v observations=%d", run, err, len(observations))
			}
			for i, out := range observations {
				round := i/2 + 1
				messages := round
				if i%2 == 1 {
					messages++
				}
				c := out.Continuation
				if out.Version != 1 || out.Kind != "helper-selected-native-continuation-v1" || out.ExecutionAuthority != "none" || out.Skill.Profile != profile || out.Evidence.Basis != "original-selected-session" || !out.Evidence.Complete || out.Uncertainty.Active || out.Uncertainty.SelectedTurnUncertain || out.Uncertainty.UnsafeFailure || out.Uncertainty.UncertainAttempts != 0 || c.Original.Sequence != 1 || c.Latest.Sequence != messages || len(c.Messages) != messages || c.Worker.RemainingTurns != 5-messages || c.Parent.Iteration != round || c.Continuation.JobID != "checklist" || c.Producer.JobID != "initial" || c.Uncertainty.Active || c.Uncertainty.Uncertain {
					t.Fatalf("wrong selected current history %d: %+v", i, out)
				}
				if out.Skill != observations[0].Skill || out.Evidence.LedgerSHA256 != observations[0].Evidence.LedgerSHA256 || c.SessionFingerprint != observations[0].Continuation.SessionFingerprint || c.Original != observations[0].Continuation.Original {
					t.Fatal("original selected session/ledger changed")
				}
				if strings.Contains(profile, "one-read-child") && (len(out.Children) != 1 || !out.Children[0].Complete || out.Children[0].InvocationID != c.Original.InvocationID) {
					t.Fatal("original child evidence changed", out.Children)
				}
				wanted := "prepare"
				if i%2 == 1 {
					wanted = "accept"
				}
				if c.CurrentRun.OriginalAction.JobID != wanted {
					t.Fatal("helper coordinate spoofed", c.CurrentRun.OriginalAction)
				}
			}
		})
	}
}
func TestSelectedNativeContinuationClosedRequest(t *testing.T) {
	for _, raw := range []string{`{}`, `{"operation":"get_current_selected_native_continuation_v1","agent":"foreign"}`, `{"operation":"get_current_selected_native_continuation_v1","round":1}`, `{"Operation":"get_current_selected_native_continuation_v1"}`, selectedContinuationQuery + ` {}`, `{"operation":"get_current_selected_native_continuation_v1","operation":"get_current_selected_native_continuation_v1"}`, nativeContinuationQuery} {
		if decodeHelperSelectedNativeContinuation([]byte(raw)) == nil {
			t.Fatal("accepted unclosed request", raw)
		}
	}
	if err := decodeHelperSelectedNativeContinuation([]byte(selectedContinuationQuery)); err != nil {
		t.Fatal(err)
	}
}
