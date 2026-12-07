package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

const selectedNativeQueryBody = `{"operation":"get_current_selected_native_dependency_v1"}`

// SCRIPTED adapter observations exercise actual admission/interpreter/journal
// paths. They are not evidence of stock SDK or live provider adherence.
type selectedDependencyEngine struct {
	*envelopeExecutionEngine
	role    string
	profile string
	after   func() error
	proofs  atomic.Int64
}

func (e *selectedDependencyEngine) NativeTaskRole() string {
	if e.role != "" {
		return e.role
	}
	if strings.HasPrefix(e.profile, "claude") {
		return "claude"
	}
	return "codex"
}
func (e *selectedDependencyEngine) AdmitSkillTask(plan *SkillInvocation) (*SkillInvocation, error) {
	copy := *plan
	copy.Profile = e.profile
	copy.Model = "captured"
	copy.ContinuationRequiresEvidence = strings.HasPrefix(e.profile, "codex")
	if strings.Contains(e.profile, "one-read-child") {
		copy.Model = "claude-sonnet-4-6"
		copy.ResolvedEffort = "high"
		copy.ContinuationRequiresEvidence = true
		copy.EffectiveTools = []string{"Read"}
		copy.Children = append([]SkillChild(nil), plan.Children...)
		copy.Children[0].Model = copy.Model
		copy.Children[0].Effort = copy.ResolvedEffort
	}
	return &copy, nil
}
func (e *selectedDependencyEngine) NativePlanControls(ctx context.Context, c *NativePlanCapture, raw json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	controls, roles, policy, err := e.boundExecutionEngine.NativePlanControls(ctx, c, raw)
	controls.Skill = e.AdmitSkillTask
	return controls, roles, policy, err
}
func (e *selectedDependencyEngine) PrepareNativePlanVerification(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, root string) (NativePlanVerifier, error) {
	controls, roles, policy, err := e.NativePlanControls(ctx, c, raw)
	if err != nil {
		return nil, err
	}
	projection, err := c.PrepareEnvelopeSnapshotVerification(ctx, "workflows/main.yml", root, controls)
	if err != nil {
		return nil, err
	}
	e.proofs.Add(1)
	if e.after != nil {
		if err = e.after(); err != nil {
			return nil, err
		}
	}
	return projection.BindEngineVerification(e.source, raw, roles, policy), nil
}
func (e *selectedDependencyEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	controls, _, _, err := e.NativePlanControls(ctx, c, raw)
	if err != nil {
		return err
	}
	return c.VerifyEnvelopeSnapshot(ctx, "workflows/main.yml", run, snap, controls)
}
func (e *selectedDependencyEngine) VerifyNativePlanAdmission(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	controls, _, _, err := e.NativePlanControls(ctx, c, raw)
	if err != nil {
		return err
	}
	p, err := c.PrepareEnvelopeSnapshotVerification(ctx, "workflows/main.yml", run.OriginID, controls)
	if err != nil {
		return err
	}
	return p.VerifyAdmission(ctx, run, snap)
}

type selectedDependencySession struct {
	*nativeTaskFixture
	engine *selectedDependencyEngine
	child  *skillChildFixture
}

func (r *selectedDependencySession) AdmitSkillTask(p *SkillInvocation) (*SkillInvocation, error) {
	return r.engine.AdmitSkillTask(p)
}
func (r *selectedDependencySession) SkillTaskPreflight(ctx context.Context, p *SkillInvocation, workspace string) error {
	return ctx.Err()
}
func (r *selectedDependencySession) RunTurn(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	session := "selected-original-session"
	if r.child != nil {
		session = r.child.Session
	}
	if req.Skill == nil {
		return SessionResult{SessionID: "ordinary-" + req.ParentWorkerID, Status: RunStatusSucceeded, Outputs: map[string]any{"structured": map[string]any{"ordinary": true}}}, nil
	}
	if strings.HasPrefix(req.Skill.Profile, "codex") {
		entries, err := req.Skill.Binding.Assets.ManifestEntries()
		if err != nil {
			return SessionResult{}, err
		}
		hash := ""
		for _, entry := range entries {
			if entry.Path == req.Skill.Binding.Entry {
				hash = entry.SHA256
			}
		}
		o := SkillObservation{Key: "original-consumption", Kind: "consumption", SessionID: session, TurnID: "original-turn", Name: req.Skill.Binding.Name, Arguments: req.Skill.Arguments, BodySHA256: hash, Raw: json.RawMessage(`{"scripted_original_consumption":true}`)}
		raw, _ := json.Marshal(o)
		var data map[string]any
		_ = json.Unmarshal(raw, &data)
		emit(ProviderEvent{Type: "skill_evidence", SessionID: session, Data: data})
	} else {
		for _, kind := range []string{"invocation", "result"} {
			o := SkillObservation{Key: kind + ":original", Kind: kind, SessionID: session, CallID: "original-skill-call", Name: req.Skill.Binding.Name, Arguments: req.Skill.Arguments, Raw: json.RawMessage(`{"scripted_original_invocation":true}`)}
			raw, _ := json.Marshal(o)
			var data map[string]any
			_ = json.Unmarshal(raw, &data)
			emit(ProviderEvent{Type: "skill_evidence", SessionID: session, Data: data})
		}
	}
	result := SessionResult{SessionID: session, Status: RunStatusSucceeded, Outputs: map[string]any{"structured": map[string]any{"original": true}}}
	if r.child != nil {
		for _, original := range r.child.Observations {
			raw, _ := json.Marshal(original)
			raw = []byte(strings.ReplaceAll(string(raw), "admitted-child", req.Skill.Children[0].Type))
			var o SkillChildObservation
			_ = json.Unmarshal(raw, &o)
			if o.Kind == "permit" {
				if err := req.AuthorizeSkillChild(ctx, o); err != nil {
					return SessionResult{}, err
				}
			} else {
				var data map[string]any
				_ = json.Unmarshal(raw, &data)
				emit(ProviderEvent{Type: "skill_child_evidence", SessionID: session, Data: data})
			}
			if o.Kind == "parent_terminal" {
				update, err := SkillChildUsage(childRaw(o))
				if err != nil {
					return SessionResult{}, err
				}
				result.Outputs["usage"] = update.Usage
				result.Outputs["cost_usd"] = update.CostUSD
				result.Outputs["usage_counter_basis"] = update.CounterBasis
				result.Outputs["provider"] = update.Provider
				result.Outputs["model"] = update.Model
			}
		}
	}
	return result, nil
}

func selectedDependencyFixture(t *testing.T, profile string, inspect func(context.Context, *taskStateService, ActionContext) error, catalog ...bool) (*Executor, *SQLiteStore, *selectedDependencyEngine, RunRequest) {
	t.Helper()
	source := "on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}\n" + strings.Replace(nativeDependencySource, "          output:", "          skill: {input: selected, evidence: {invocation: required}}\n          output:", 1)
	if len(catalog) >= 1 && catalog[0] {
		source = strings.Replace(source, "agent: reviewer.yaml", "agent: {select: review, definitions: {review: reviewer.yaml}}", 1)
	}
	if len(catalog) >= 2 && catalog[1] {
		source = strings.Replace(source, "  native:\n", "  native:\n    needs: [baseline]\n", 1)
		source += `  baseline:
    steps:
      - id: baseline
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: Independent baseline, turns: 3, output: {schema: {type: object}, repair-attempts: 0}}
  verifier:
    needs: [accept]
    steps:
      - id: verifier
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: Independent verifier, turns: 3, output: {schema: {type: object}, repair-attempts: 0}}
`
	}
	var child *skillChildFixture
	if strings.Contains(profile, "one-read-child") {
		_, _, f := childLedgerFixture(t, "selected-child")
		child = &f
		source = strings.Replace(source, "skill: {input: selected, evidence: {invocation: required}}", fmt.Sprintf("skill: {input: selected, resources: [reference.txt], children: [{name: review, prompt: %q, description: %q, tools: [Read], resources: [reference.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}], evidence: {invocation: required, children: [review]}}", f.Prompt, f.Description), 1)
		source = strings.Replace(source, "model: captured", "model: claude-sonnet-4-6", 1)
	}
	e, store, base, _, req := nativeDependencyFixture(t, source, inspect)
	engine := &selectedDependencyEngine{envelopeExecutionEngine: base, profile: profile}
	e.Agents = engine
	recaptureEnvelopeFixture(t, &req, base, func(record *NativePlanRecord) {
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "selected/SKILL.md", Mode: 0644, Data: []byte("---\nname: probe\ndescription: Review\n---\nOriginal selected instructions\n")}}, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "selected/reference.txt", Mode: 0644, Data: []byte("Original selected reference\n")}})
		record.Selection.Inputs = map[string]any{"selected": map[string]any{"directory": "/original/selected"}}
		record.Selection.Skills = []NativePlanSkill{{Input: "selected", Prefix: "selected"}}
	})
	req.Inputs = req.NativePlan.Capture.Record().Selection.Inputs
	entries := []AssetInput{}
	paths := []string{}
	for _, s := range req.NativePlan.Capture.Record().Sources {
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
	recaptureEnvelopeFixture(t, &req, base, func(record *NativePlanRecord) {
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: binding, Paths: paths}
	})
	e.Workers.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return &selectedDependencySession{nativeTaskFixture: base.target, engine: engine, child: child}, nil, nil, nil
	}
	return e, store, engine, req
}

func TestSelectedNativeDependencyOriginalInitial(t *testing.T) {
	for _, profile := range []string{"codex-app-server@0.172.0/local-skill-no-delegation-v1", "claude-sdk@0.3.334/local-skill-v1"} {
		t.Run(profile, func(t *testing.T) {
			var observed bool
			e, _, engine, req := selectedDependencyFixture(t, profile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				d, revoke, err := s.capability(ctx, "execute", ac)
				if err != nil {
					return err
				}
				defer revoke()
				code, raw, err := nativeDependencyRPC(ctx, s, d.Token, selectedNativeQueryBody)
				if err != nil || code != 200 {
					return fmt.Errorf("selected initial %d %s %v", code, raw, err)
				}
				var got HelperSelectedNativeDependencyEvidence
				if err = json.Unmarshal(raw, &got); err != nil {
					return err
				}
				if got.Version != 1 || got.Dependency.Version != 2 || got.Dependency.Worker.Status != "idle" || got.Skill.Profile != profile || got.Skill.Identity != got.Dependency.SkillIdentity || !got.Evidence.Complete || len(got.Children) != 0 || got.Dependency.Message.Sequence != 1 {
					return fmt.Errorf("wrong selected projection: %s", raw)
				}
				code, v2, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query)
				if err != nil || code != 200 {
					return fmt.Errorf("existing v2 %d %s %v", code, v2, err)
				}
				expected, _ := json.Marshal(got.Dependency)
				if !JSONValuesEqual(json.RawMessage(v2), json.RawMessage(expected)) {
					return fmt.Errorf("nested v2 drift: %s %s", v2, expected)
				}
				observed = true
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || !observed || engine.proofs.Load() < 2 {
				t.Fatal(run, err, observed, engine.proofs.Load())
			}
		})
	}
}
