package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
)

func componentVerifiedBuild(t *testing.T) {
	t.Helper()
	commit, dirty, fingerprint := buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint
	t.Cleanup(func() { buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = commit, dirty, fingerprint })
	buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = strings.Repeat("a", 40), "false", strings.Repeat("b", 64)
}

func componentFixture(t *testing.T) DispatchComponentIntent {
	t.Helper()
	entry, _ := entryPureFixture(t)
	for _, root := range []string{entry.Intent.Scope.OriginalRoot, entry.Intent.DerivedRoot} {
		put(t, root, "workflows/main.yml", "on: {workflow_call: {}}\njobs: {child: {uses: workflows/component.yml}}\n")
		put(t, root, "workflows/component.yml", `on: {workflow_call: {inputs: {claim: {type: string, required: true}, mode: {type: string, default: initial}, definition: {type: string}, turns: {type: number}, task_input: {type: object, default: {}}}}}
jobs:
  initial:
    if: "${{ inputs.mode == 'initial' and inputs.task_input.task.id == 'task-one' }}"
    steps:
      - uses: agent/run
        with:
          agent: {select: '${{ inputs.definition }}', definitions: {reviewer: reviewer.yaml}}
          prompt: '${{ inputs.claim }}'
          input: '${{ inputs.task_input }}'
          turns: '${{ inputs.turns }}'
          output: {format: json, repair-attempts: 0, schema: {type: object}}
`)
	}
	a, err := Capture(entry.Intent.Scope.OriginalRoot)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Capture(entry.Intent.DerivedRoot)
	if err != nil {
		t.Fatal(err)
	}
	entry.Intent.Scope.OriginalDigest, entry.Intent.DerivedDigest = a.Digest(), b.Digest()
	return DispatchComponentIntent{Intent: entry.Intent, Component: "workflows/component.yml", Job: "initial", Step: 1, InputsClassification: "nonsecret", Inputs: map[string]any{"definition": "reviewer", "turns": 3, "task_input": map[string]any{"task": map[string]any{"id": "task-one"}}}, OriginalComponentFileSHA256: componentFileSHA(a, "workflows/component.yml"), DerivedComponentFileSHA256: componentFileSHA(b, "workflows/component.yml")}
}

func componentInspect(t *testing.T, i DispatchComponentIntent) *DispatchComponentEvidence {
	t.Helper()
	p, err := InspectDispatchComponentControls(t.Context(), i)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func componentDefaultSkillFixture(t *testing.T) DispatchComponentIntent {
	t.Helper()
	i := componentFixture(t)
	for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
		name := filepath.Join(root, i.Component)
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(raw), "inputs: {claim:", fmt.Sprintf("inputs: {selected: {type: skill, default: {directory: %q}}, subject: {type: string, required: true}, claim:", filepath.Join(root, "component-skills/review")), 1)
		text = strings.Replace(text, "          output:", "          skill: {input: selected, arguments: 'Review ${{ inputs.subject }}', resources: [note.txt], evidence: {invocation: required}}\n          output:", 1)
		put(t, root, i.Component, text)
		put(t, root, "workflows/reviewer.yaml", "name: reviewer\ndescription: Review task\nmodel: sonnet\ninstructions: Review\n")
		put(t, root, "component-skills/review/SKILL.md", "---\nname: component-default\ndescription: Review one captured task\n---\nRead note.txt.\n")
		put(t, root, "component-skills/review/note.txt", "PRIVATE_DEFAULT_SKILL_RESOURCE\n")
		d, err := ReadDescriptor(root)
		if err != nil {
			t.Fatal(err)
		}
		d.Resources = append(d.Resources, "component-skills/")
		writeDispatcherDescriptor(t, root, *d)
	}
	a, err := Capture(i.Intent.Scope.OriginalRoot)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Capture(i.Intent.DerivedRoot)
	if err != nil {
		t.Fatal(err)
	}
	i.Intent.Scope.OriginalDigest, i.Intent.DerivedDigest = a.Digest(), b.Digest()
	i.OriginalComponentFileSHA256, i.DerivedComponentFileSHA256 = componentFileSHA(a, i.Component), componentFileSHA(b, i.Component)
	i.Inputs["subject"] = "PRIVATE_DEFAULT_SKILL_ARGUMENT"
	return i
}

func TestDispatchComponentControlsResolvesCapturedSkillDefaults(t *testing.T) {
	componentVerifiedBuild(t)
	i := componentDefaultSkillFixture(t)
	implicit := componentInspect(t, i)
	if implicit.Status != "controls_admitted" || implicit.Scoped == nil || implicit.Scoped.SkillStatus != "admitted" || implicit.TaskPayload != "not_validated" {
		t.Fatal("omitted captured skill default was not admitted", implicit)
	}
	i.Inputs["selected"] = map[string]any{"directory": filepath.Join(i.Intent.DerivedRoot, "component-skills/review")}
	explicit := componentInspect(t, i)
	if explicit.Status != "controls_admitted" || explicit.Scoped == nil || explicit.Scoped.Identity != implicit.Scoped.Identity {
		t.Fatal("identical explicit/default selections disagree", implicit, explicit)
	}
	raw, _ := json.Marshal(explicit)
	for _, private := range []string{i.Intent.DerivedRoot, "PRIVATE_DEFAULT_SKILL_RESOURCE", "PRIVATE_DEFAULT_SKILL_ARGUMENT", "PRIVATE_TOKEN"} {
		if strings.Contains(string(raw), private) {
			t.Fatal("default source/input material escaped", private)
		}
	}
	if _, err := os.Stat(filepath.Join(i.Intent.Scope.Workspace, ".agent-workflow")); !os.IsNotExist(err) {
		t.Fatal("default resolution opened state", err)
	}
}

func TestDispatchComponentControlsHoldsInvalidSkillDefaultsAndInputs(t *testing.T) {
	componentVerifiedBuild(t)
	for _, variant := range []string{"explicit-null", "unknown-input", "foreign-default", "unadmitted-default", "missing-default"} {
		t.Run(variant, func(t *testing.T) {
			i := componentDefaultSkillFixture(t)
			switch variant {
			case "explicit-null":
				i.Inputs["selected"] = nil
			case "unknown-input":
				i.Inputs["unknown"] = "PRIVATE_UNKNOWN_CONTROL"
			case "unadmitted-default":
				put(t, i.Intent.DerivedRoot, "component-skills/review/SKILL.md", "Not admitted skill metadata\n")
			case "foreign-default", "missing-default":
				selected := filepath.Join(i.Intent.DerivedRoot, "component-skills/missing")
				if variant == "foreign-default" {
					selected = filepath.Join(t.TempDir(), "never-read")
				}
				name := filepath.Join(i.Intent.DerivedRoot, i.Component)
				raw, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				put(t, i.Intent.DerivedRoot, i.Component, strings.Replace(string(raw), filepath.Join(i.Intent.DerivedRoot, "component-skills/review"), selected, 1))
			}
			capture, err := Capture(i.Intent.DerivedRoot)
			if err != nil {
				t.Fatal(err)
			}
			i.Intent.DerivedDigest, i.DerivedComponentFileSHA256 = capture.Digest(), componentFileSHA(capture, i.Component)
			proof, err := InspectDispatchComponentControls(t.Context(), i)
			if err == nil && (proof.Status == "controls_admitted" || proof.Scoped != nil) {
				t.Fatal("invalid default/control input gained a key", proof)
			}
			if err != nil && (strings.Contains(err.Error(), i.Intent.DerivedRoot) || strings.Contains(err.Error(), "PRIVATE_")) {
				t.Fatal("default refusal exposed private source/input", err)
			}
		})
	}
}

func TestDispatchComponentControlsIgnoresUnselectedSkillSources(t *testing.T) {
	componentVerifiedBuild(t)
	for _, selectedSkill := range []bool{false, true} {
		for _, variant := range []string{"foreign-default", "missing-default", "foreign-explicit"} {
			t.Run(fmt.Sprintf("selected-skill-%t/%s", selectedSkill, variant), func(t *testing.T) {
				i := componentFixture(t)
				if selectedSkill {
					i = componentDefaultSkillFixture(t)
				}
				baseline := componentInspect(t, i)
				if baseline.Status != "controls_admitted" || baseline.Scoped == nil {
					t.Fatal("positive control failed", baseline)
				}
				unused := filepath.Join(t.TempDir(), "foreign-never-read")
				if variant == "missing-default" {
					unused = filepath.Join(i.Intent.DerivedRoot, "missing-unused-skill")
				}
				for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
					name := filepath.Join(root, i.Component)
					raw, err := os.ReadFile(name)
					if err != nil {
						t.Fatal(err)
					}
					declaration := fmt.Sprintf("inputs: {unused_skill: {type: skill, default: {directory: %q}}, ", unused)
					put(t, root, i.Component, strings.Replace(string(raw), "inputs: {", declaration, 1))
				}
				if variant == "foreign-explicit" {
					i.Inputs["unused_skill"] = map[string]any{"directory": unused}
				}
				a, err := Capture(i.Intent.Scope.OriginalRoot)
				if err != nil {
					t.Fatal(err)
				}
				b, err := Capture(i.Intent.DerivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				i.Intent.Scope.OriginalDigest, i.Intent.DerivedDigest = a.Digest(), b.Digest()
				i.OriginalComponentFileSHA256, i.DerivedComponentFileSHA256 = componentFileSHA(a, i.Component), componentFileSHA(b, i.Component)
				actual := componentInspect(t, i)
				if actual.Status != "controls_admitted" || actual.Scoped == nil || actual.Scoped.Identity != baseline.Scoped.Identity || actual.Identity == baseline.Identity {
					t.Fatal("unused skill changed relevant controls or disappeared from full provenance", baseline, actual)
				}
				encoded, _ := json.Marshal(actual)
				if strings.Contains(string(encoded), unused) {
					t.Fatal("unused source reference escaped")
				}
				if _, err := os.Stat(filepath.Join(i.Intent.Scope.Workspace, ".agent-workflow")); !os.IsNotExist(err) {
					t.Fatal("irrelevant source inspection opened state", err)
				}
			})
		}
	}
}

func TestDispatchComponentControlsProofDomainsFailExactComparison(t *testing.T) {
	componentVerifiedBuild(t)
	i := componentFixture(t)
	proof := componentInspect(t, i)
	entry, _ := entryPureFixture(t)
	// This separate captured workflow has complete real inputs, so the control
	// passes comparison with the actual independently inspected pure identity.
	entry.Intent.Inputs = map[string]any{"request": "complete task"}
	bound := DispatchWorkflowIntent{Intent: entry.Intent}.BoundIntent()
	request, _, err := CaptureDispatchPlan(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	report := clirunner.InspectPlan(t.Context(), request)
	if !report.Bound || report.Identity == "" {
		t.Fatal("independent exact comparison control was not bound", report)
	}
	bound.ExpectedPureIdentity = report.Identity
	if err := CompareDispatchPureIdentity(bound, report); err != nil {
		t.Fatal("matching actual pure identity failed", err)
	}
	for _, domain := range []string{proof.Identity, proof.Scoped.Identity} {
		bound.ExpectedPureIdentity = domain
		if err := CompareDispatchPureIdentity(bound, report); err == nil || err.Error() != "dispatcher pure plan identity differs" {
			t.Fatal("component identity bypassed exact pure comparison", err)
		}
	}
}

func TestDispatchComponentControlsSeparateProofAndPayload(t *testing.T) {
	componentVerifiedBuild(t)
	i := componentFixture(t)
	p := componentInspect(t, i)
	if p.Status != "controls_admitted" || len(p.Identity) != 64 || p.Scoped == nil || p.Scoped.Status != "admitted" || p.ExecutionAuthority != "none" || p.TaskPayload != "not_validated" || p.EffectiveControls.Turns != 3 {
		t.Fatalf("missing controls-only evidence: %#v", p)
	}
	i.ExpectedIdentity = p.Identity
	if same := componentInspect(t, i); same.Identity != p.Identity {
		t.Fatal("exact recapture changed proof")
	}
	i.ExpectedIdentity = ""
	i.Inputs["claim"] = "different-private-execution-value"
	changed := componentInspect(t, i)
	if changed.Identity == p.Identity || changed.Scoped.Identity != p.Scoped.Identity {
		t.Fatal("execution input leaked into relevant component")
	}
	i.Inputs["turns"] = 4
	if changed := componentInspect(t, i); changed.Scoped.Identity == p.Scoped.Identity {
		t.Fatal("changed turns reused component")
	}
	raw, _ := json.Marshal(changed)
	for _, private := range []string{i.Intent.Scope.Workspace, i.Intent.DerivedRoot, "PRIVATE_TOKEN", "different-private-execution-value"} {
		if strings.Contains(string(raw), private) {
			t.Fatal("private material escaped", private)
		}
	}
	bound := DispatchWorkflowIntent{Intent: i.Intent, ExpectedPureIdentity: p.Identity}.BoundIntent()
	if _, err := InspectDispatchPlanPure(t.Context(), bound); err == nil {
		t.Fatal("component proof satisfied legacy pure identity")
	}
	if _, err := os.Stat(filepath.Join(i.Intent.Scope.Workspace, ".agent-workflow")); !os.IsNotExist(err) {
		t.Fatal("component inspection opened state", err)
	}
}

func TestDispatchComponentControlsHoldsMissingAndRuntimeContexts(t *testing.T) {
	componentVerifiedBuild(t)
	for _, variant := range []string{"missing-nested", "inactive", "missing-definition", "unknown-definition", "runtime-guard", "deep-guard", "unverified-build"} {
		t.Run(variant, func(t *testing.T) {
			i := componentFixture(t)
			switch variant {
			case "missing-nested":
				i.Inputs["task_input"] = map[string]any{}
			case "inactive":
				i.Inputs["mode"] = "retry"
			case "missing-definition":
				delete(i.Inputs, "definition")
			case "unknown-definition":
				i.Inputs["definition"] = "other"
			case "runtime-guard", "deep-guard":
				p := filepath.Join(i.Intent.DerivedRoot, i.Component)
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				guard := "needs.helper.outputs.result == 'x'"
				if variant == "deep-guard" {
					guard = strings.Repeat("not ", 100) + "true"
				}
				raw = []byte(strings.Replace(string(raw), "inputs.mode == 'initial' and inputs.task_input.task.id == 'task-one'", guard, 1))
				if err := os.WriteFile(p, raw, 0644); err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(raw)
				i.DerivedComponentFileSHA256 = hex.EncodeToString(sum[:])
				capture, err := Capture(i.Intent.DerivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				i.Intent.DerivedDigest = capture.Digest()
			case "unverified-build":
				old := buildinfo.Dirty
				buildinfo.Dirty = "true"
				t.Cleanup(func() { buildinfo.Dirty = old })
			}
			p := componentInspect(t, i)
			if p.Status == "controls_admitted" || p.Scoped != nil {
				t.Fatal("unresolved/inactive/unverified controls received key", p)
			}
			if variant == "missing-nested" && p.Status != "pending" {
				t.Fatal("missing nested guard was coerced into false", p)
			}
			if variant == "inactive" && p.Status != "inactive" {
				t.Fatal("known false guard lost", p)
			}
		})
	}
}

type componentMarshalTrap struct{ calls *int }

func (v componentMarshalTrap) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte(`{"directory":"/never"}`), nil
}

func TestDispatchComponentControlsRejectsGoObjectsBeforeEncoding(t *testing.T) {
	for _, target := range []string{"component", "intent", "unclassified", "coordinate"} {
		t.Run(target, func(t *testing.T) {
			i := componentFixture(t)
			for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
				name := filepath.Join(root, i.Component)
				raw, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				put(t, root, i.Component, strings.Replace(string(raw), "inputs: {claim:", "inputs: {supplied: {type: skill}, claim:", 1))
			}
			a, err := Capture(i.Intent.Scope.OriginalRoot)
			if err != nil {
				t.Fatal(err)
			}
			b, err := Capture(i.Intent.DerivedRoot)
			if err != nil {
				t.Fatal(err)
			}
			i.Intent.Scope.OriginalDigest, i.Intent.DerivedDigest = a.Digest(), b.Digest()
			i.OriginalComponentFileSHA256, i.DerivedComponentFileSHA256 = componentFileSHA(a, i.Component), componentFileSHA(b, i.Component)
			calls := 0
			trap := componentMarshalTrap{calls: &calls}
			if target == "intent" {
				i.Intent.Inputs = map[string]any{"custom": trap}
			} else {
				i.Inputs["supplied"] = trap
			}
			if target == "unclassified" {
				i.InputsClassification = ""
			}
			if target == "coordinate" {
				i.Step = 0
			}
			if _, err := InspectDispatchComponentControls(t.Context(), i); err == nil || calls != 0 {
				t.Fatalf("Go input executed or admitted: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestDispatchComponentControlsRejectsForeignSourceAndWire(t *testing.T) {
	componentVerifiedBuild(t)
	for _, variant := range []string{"original-file", "derived-file", "package", "original-package", "file-drift", "mode-drift", "member-drift", "foreign", "coordinate", "catalog", "inline-yaml", "foreign-scope", "minted-scope", "case-alias", "duplicate"} {
		t.Run(variant, func(t *testing.T) {
			i := componentFixture(t)
			switch variant {
			case "original-file":
				i.OriginalComponentFileSHA256 = strings.Repeat("c", 64)
			case "derived-file":
				i.DerivedComponentFileSHA256 = strings.Repeat("c", 64)
			case "package":
				i.Intent.DerivedDigest = strings.Repeat("c", 64)
			case "original-package":
				i.Intent.Scope.OriginalDigest = strings.Repeat("c", 64)
			case "file-drift":
				put(t, i.Intent.DerivedRoot, i.Component, "jobs: {}\n")
			case "mode-drift":
				if err := os.Chmod(filepath.Join(i.Intent.DerivedRoot, i.Component), 0755); err != nil {
					t.Fatal(err)
				}
			case "member-drift":
				if err := os.Remove(filepath.Join(i.Intent.DerivedRoot, "workflows/reviewer.yaml")); err != nil {
					t.Fatal(err)
				}
			case "foreign":
				i.Component = "workflows/fix.yml"
			case "coordinate":
				i.Step = 2
			case "catalog":
				d, err := ReadDescriptor(i.Intent.DerivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				put(t, i.Intent.DerivedRoot, "workflows/renamed.yml", "jobs: {noop: {steps: [{run: echo never, shell: bash}]}}\n")
				d.Skills[1].Workflow = "workflows/renamed.yml"
				writeDispatcherDescriptor(t, i.Intent.DerivedRoot, *d)
				p, err := Capture(i.Intent.DerivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				i.Intent.DerivedDigest = p.Digest()
			}
			raw, _ := json.Marshal(i)
			if variant == "inline-yaml" {
				raw = append(raw[:len(raw)-1], []byte(`,"yaml":"jobs: {}"}`)...)
			}
			if variant == "case-alias" {
				raw = []byte(strings.Replace(string(raw), `"component":`, `"Component":`, 1))
			}
			if variant == "duplicate" {
				raw = append(raw[:len(raw)-1], []byte(`,"step":1}`)...)
			}
			bridge, err := newDispatcherBridge(i.Intent.Scope, json.RawMessage(`{"scope":"original"}`), dispatcherOperations{})
			if err != nil {
				t.Fatal(err)
			}
			if variant == "foreign-scope" || variant == "minted-scope" {
				var decoded map[string]any
				if json.Unmarshal(raw, &decoded) != nil {
					t.Fatal("bad fixture")
				}
				scope := decoded["intent"].(map[string]any)["scope"].(map[string]any)
				if variant == "minted-scope" {
					scope["original_digest"] = strings.Repeat("e", 64)
				} else {
					scope["request_id"] = "foreign"
				}
				raw, _ = json.Marshal(decoded)
			}
			if result, err := bridge.handle(t.Context(), dispatcherCall{Version: 1, Operation: "inspect_component_controls_v1", Payload: raw}); err == nil {
				if variant == "coordinate" && strings.Contains(string(result), `"status":"unsupported"`) {
					return
				}
				t.Fatal("foreign source or invalid wire admitted", variant)
			}
		})
	}
}
