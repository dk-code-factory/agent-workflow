package plugins

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func entryPureFixture(t *testing.T) (DispatchEntryPlanIntent, json.RawMessage) {
	t.Helper()
	i, raw := dispatchProtocolFixture(t)
	for _, root := range []string{i.Scope.OriginalRoot, i.DerivedRoot} {
		d, err := ReadDescriptor(root)
		if err != nil {
			t.Fatal(err)
		}
		d.Skills = append(d.Skills, Skill{Name: "dk-pr-fix", Path: "skills/dk-pr-fix/SKILL.md", Workflow: "workflows/fix.yml"})
		put(t, root, "skills/dk-pr-fix/SKILL.md", "---\nname: dk-pr-fix\ndescription: Main workflow\n---\nRun the workflow.\n")
		put(t, root, "workflows/fix.yml", "on: {workflow_call: {inputs: {request: {type: string, required: true}}}}\njobs: {fix: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: '${{ inputs.request }}'}}]}}\n")
		put(t, root, "workflows/reviewer.yaml", "name: reviewer\ndescription: Review task\nmodel: sonnet\ninstructions: Review\ntool-policy: read-only\n")
		writeDispatcherDescriptor(t, root, *d)
	}
	put(t, i.Scope.Workspace, "agents.yml", "agent-runtime: native\nagents:\n  native:\n    provider: claude-sdk\n    bridge: bridge.mjs\n    model: sonnet\n    tools: [Read]\n    authentication: {mode: native, credential-env: PRIVATE_TOKEN}\n")
	put(t, i.Scope.Workspace, "bridge.mjs", "throw new Error('must stay cold')\n")
	put(t, i.Scope.Workspace, "node_modules/@anthropic-ai/claude-agent-sdk/package.json", `{"version":"0.3.332"}`)
	a, err := Capture(i.Scope.OriginalRoot)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Capture(i.DerivedRoot)
	if err != nil {
		t.Fatal(err)
	}
	i.Scope.OriginalDigest, i.DerivedDigest = a.Digest(), b.Digest()
	return DispatchEntryPlanIntent{Intent: i, Entry: "dk-pr-fix"}, raw
}

func TestDispatchEntryPurePreservesScopeAndMissingInputContract(t *testing.T) {
	i, raw := entryPureFixture(t)
	bridge, err := newDispatcherBridge(i.Intent.Scope, raw, dispatcherOperations{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := bridge.handle(t.Context(), dispatchProtocolCall(t, "inspect_entry_plan_pure_v1", i))
	if err != nil {
		t.Fatal(err)
	}
	var p DispatchEntryPlanEvidence
	if json.Unmarshal(got, &p) != nil || p.Entry != "dk-pr-fix" || p.CallerSkill != "demo" || p.Plan.Identity != "" || p.Plan.ExecutionAuthority != "none" || p.Status != "unsupported" {
		t.Fatal("cross-entry evidence changed scope or invented inputs", string(got))
	}
	if !strings.Contains(string(got), "unresolved_workflow_inputs") {
		t.Fatal("missing honest missing-input diagnostic", string(got))
	}
	for _, value := range []string{i.Intent.Scope.Workspace, i.Intent.DerivedRoot, "PRIVATE_TOKEN", "must stay cold"} {
		if strings.Contains(string(got), value) {
			t.Fatal("private value escaped", value)
		}
	}
	if _, err := os.Stat(filepath.Join(i.Intent.Scope.Workspace, ".agent-workflow")); !os.IsNotExist(err) {
		t.Fatal("cold inspection touched state", err)
	}
}

func TestDispatchEntryPureRejectsInvalidTargetsAndCaptureDrift(t *testing.T) {
	for _, variant := range []string{"traversal", "path", "foreign", "empty", "missing", "scope", "host", "original", "derived", "catalog-rebinding", "catalog-removal", "duplicate", "foreign-package", "malformed-target", "missing-target-file", "expected", "role"} {
		t.Run(variant, func(t *testing.T) {
			i, raw := entryPureFixture(t)
			bridge, err := newDispatcherBridge(i.Intent.Scope, raw, dispatcherOperations{})
			if err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "traversal":
				i.Entry = "../dk-pr-fix"
			case "path":
				i.Entry = "workflows/fix.yml"
			case "foreign":
				i.Entry = "other-package:dk-pr-fix"
			case "empty":
				i.Entry = ""
			case "missing":
				i.Entry = "undeclared"
			case "scope":
				i.Intent.Scope.Skill = "dk-pr-fix"
			case "host":
				i.Intent.Scope.HostDigest = strings.Repeat("f", 64)
			case "original":
				i.Intent.Scope.OriginalDigest = strings.Repeat("f", 64)
			case "derived":
				i.Intent.DerivedDigest = strings.Repeat("f", 64)
			case "expected":
				i.ExpectedIdentity = strings.Repeat("f", 64)
			case "role":
				i.NativeRole = "../native"
			case "malformed-target":
				put(t, i.Intent.DerivedRoot, "workflows/fix.yml", "invalid: [\n")
			case "missing-target-file":
				if err := os.Remove(filepath.Join(i.Intent.DerivedRoot, "workflows/fix.yml")); err != nil {
					t.Fatal(err)
				}
			default:
				d, _ := ReadDescriptor(i.Intent.DerivedRoot)
				if variant == "foreign-package" {
					d.Name = "foreign-package"
				} else if variant == "catalog-removal" {
					d.Skills = d.Skills[:1]
				} else if variant == "duplicate" {
					d.Skills[1].Workflow = d.Skills[0].Workflow
				} else {
					d.Skills[1].Workflow = "workflows/alias.yml"
					put(t, i.Intent.DerivedRoot, "workflows/alias.yml", "jobs: {work: {steps: [{run: echo alias}]}}\n")
				}
				writeDispatcherDescriptor(t, i.Intent.DerivedRoot, *d)
				if p, err := Capture(i.Intent.DerivedRoot); err == nil {
					i.Intent.DerivedDigest = p.Digest()
				}
			}
			if _, err := bridge.handle(t.Context(), dispatchProtocolCall(t, "inspect_entry_plan_pure_v1", i)); err == nil {
				t.Fatal("unsafe inspection accepted")
			}
		})
	}
}

func TestDispatchEntryPureWireIsExact(t *testing.T) {
	for _, raw := range []string{`{"Entry":"main"}`, `{"entry":"a","entry":"b"}`, `{"intent":{"Scope":{}}}`, `{"intent":{"scope":{"Skill":"a"}}}`, `{"intent":{"inputs":{"n":{"x":1,"x":2}}}}`, `{"entry":"main","purpose":"workflow"}`, `{"entry":"main","result_job":"work"}`, `{"entry":"main","expected_pure_identity":"a"}`} {
		var i DispatchEntryPlanIntent
		if json.Unmarshal([]byte(raw), &i) == nil {
			t.Fatal("nonexact wire accepted", raw)
		}
	}
	deep := `{"intent":{"inputs":{"n":` + strings.Repeat(`[`, 130) + `0` + strings.Repeat(`]`, 130) + `}}}`
	var i DispatchEntryPlanIntent
	if json.Unmarshal([]byte(deep), &i) == nil {
		t.Fatal("nesting limit bypassed")
	}
}
