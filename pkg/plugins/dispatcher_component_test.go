package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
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
