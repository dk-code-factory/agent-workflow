package plugins

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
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

func entryClosureFixture(t *testing.T) DispatchEntryPlanIntent {
	t.Helper()
	i, _ := entryPureFixture(t)
	for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
		// The caller loads the child first; both target call sites then reuse the
		// canonical collector cache. Its transitive definition must still count.
		put(t, root, "workflows/main.yml", "on: {workflow_call: {inputs: {request: {type: string}}}}\njobs: {shared: {uses: workflows/target-child.yml, with: {request: '${{ inputs.request }}'}}}\n")
		put(t, root, "workflows/fix.yml", `on: {workflow_call: {inputs: {request: {type: string, required: true}}}}
jobs:
  one: {uses: workflows/target-child.yml, with: {request: '${{ inputs.request }}'}}
  two: {uses: workflows/target-child.yml, with: {request: '${{ inputs.request }}'}}
  helper:
    steps:
      - uses: docker://alpine:3
        with: {entrypoint: sh, args: target-helpers/run.sh}
        files: [target-helpers]
  lifecycle:
    steps:
      - uses: agent/run
        with: {agent: reviewer.yaml, prompt: Review}
        finally: [{uses: agent/run, with: {agent: target-finally.yaml, prompt: Cleanup}}]
`)
		put(t, root, "workflows/target-child.yml", "on: {workflow_call: {inputs: {request: {type: string}}}}\njobs: {native: {steps: [{uses: agent/run, with: {agent: target-agents, prompt: '${{ inputs.request }}'}}]}}\n")
		put(t, root, "workflows/target-agents/reviewer.yaml", "name: reviewer\ndescription: Review task\ninstructions: Review unchanged code\ntool-policy: read-only\n")
		put(t, root, "workflows/target-helpers/run.sh", "#!/bin/sh\necho never-executed\n")
		put(t, root, "workflows/target-finally.yaml", "name: cleanup\ndescription: Clean up\ninstructions: Inspect cleanup\ntool-policy: read-only\n")
		if err := os.MkdirAll(filepath.Join(root, "workflows/target-helpers/empty"), 0755); err != nil {
			t.Fatal(err)
		}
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
	if len(a.workflowCalls["workflows/fix.yml"]) != 1 || a.workflowFiles["workflows/fix.yml"]["workflows/target-agents/reviewer.yaml"] || !a.workflowFiles["workflows/target-child.yml"]["workflows/target-agents/reviewer.yaml"] {
		t.Fatal("shared call provenance expanded or lost the actual child definition")
	}
	return i
}

func TestDispatchEntryPureRejectsFreshTargetClosureReplacement(t *testing.T) {
	for _, name := range []string{"workflows/fix.yml", "workflows/target-child.yml", "workflows/target-agents/reviewer.yaml", "workflows/target-helpers/run.sh", "workflows/target-finally.yaml", "workflows/target-agents", "workflows/target-helpers", "workflows/target-helpers/empty"} {
		for _, change := range []string{"content", "mode"} {
			if change == "content" && filepath.Ext(name) == "" {
				continue
			}
			t.Run(name+"/"+change, func(t *testing.T) {
				i := entryClosureFixture(t)
				file := filepath.Join(i.Intent.DerivedRoot, name)
				if change == "mode" {
					if err := os.Chmod(file, 0700); err != nil {
						t.Fatal(err)
					}
				} else {
					raw, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					put(t, i.Intent.DerivedRoot, name, string(raw)+"\n# freshly substituted content\n")
				}
				fresh, err := Capture(i.Intent.DerivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				i.Intent.DerivedDigest = fresh.Digest()
				// No expected proof is supplied: preservation is independently
				// enforced at the first inspection of this exact fresh capture.
				if _, err := InspectDispatchEntryPlanPure(t.Context(), i); err == nil || !strings.Contains(err.Error(), "target dependency closure differs") {
					t.Fatal("fresh substituted target closure accepted", err)
				}
			})
		}
	}
	for _, change := range []string{"add-member", "remove-member"} {
		t.Run(change, func(t *testing.T) {
			i := entryClosureFixture(t)
			if change == "add-member" {
				put(t, i.Intent.DerivedRoot, "workflows/target-helpers/extra.sh", "echo newly-added\n")
			} else if err := os.Remove(filepath.Join(i.Intent.DerivedRoot, "workflows/target-helpers/run.sh")); err != nil {
				t.Fatal(err)
			}
			fresh, err := Capture(i.Intent.DerivedRoot)
			if err != nil {
				t.Fatal(err)
			}
			i.Intent.DerivedDigest = fresh.Digest()
			if _, err := InspectDispatchEntryPlanPure(t.Context(), i); err == nil || !strings.Contains(err.Error(), "target dependency closure differs") {
				t.Fatal("fresh target closure membership drift accepted", err)
			}
		})
	}
}

func TestDispatchEntryPureKeepsUnrelatedProjectionAndProspectiveInputs(t *testing.T) {
	i := entryClosureFixture(t)
	before, err := InspectDispatchEntryPlanPure(t.Context(), i)
	if err != nil {
		t.Fatal(err)
	}
	put(t, i.Intent.DerivedRoot, "assets/raw.bin", "permitted unrelated specialized resource")
	fresh, err := Capture(i.Intent.DerivedRoot)
	if err != nil {
		t.Fatal(err)
	}
	i.Intent.DerivedDigest = fresh.Digest()
	i.Intent.Inputs = map[string]any{"request": "proposed input only"}
	put(t, i.Intent.Scope.Workspace, "agents.yml", "agent-runtime: native\nagents:\n  native:\n    provider: claude-sdk\n    bridge: bridge.mjs\n    model: changed-configured-model\n    tools: [Read]\n    authentication: {mode: native, credential-env: PRIVATE_TOKEN}\n")
	after, err := InspectDispatchEntryPlanPure(t.Context(), i)
	if err != nil || after.TargetDigest != before.TargetDigest || after.Plan.ConfigSHA256 == before.Plan.ConfigSHA256 || after.Plan.InputsDigest == before.Plan.InputsDigest {
		t.Fatal("unchanged target rejected permitted prospective capture changes", after, err)
	}
}

func TestDispatchEntryPureWithholdsUnverifiedEngineProof(t *testing.T) {
	savedCommit, savedDirty, savedFingerprint := buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint
	t.Cleanup(func() {
		buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = savedCommit, savedDirty, savedFingerprint
	})
	i, _ := entryPureFixture(t)
	i.Intent.Inputs = map[string]any{"request": "classified proposed request"}
	buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = strings.Repeat("a", 40), "false", strings.Repeat("b", 64)
	verified, err := InspectDispatchEntryPlanPure(t.Context(), i)
	if err != nil || verified.Identity == "" || verified.Status != "structurally_admitted" {
		t.Fatal("verified control did not produce structural evidence", verified, err)
	}
	for _, test := range []struct{ name, commit, dirty, fingerprint string }{
		{"default", "development", "unknown", "unrecorded"},
		{"development", "development", "false", strings.Repeat("b", 64)},
		{"dirty", strings.Repeat("a", 40), "true", strings.Repeat("b", 64)},
		{"unknown-dirty", strings.Repeat("a", 40), "unknown", strings.Repeat("b", 64)},
		{"unrecorded", strings.Repeat("a", 40), "false", "unrecorded"},
		{"missing-commit", "", "false", strings.Repeat("b", 64)},
		{"missing-fingerprint", strings.Repeat("a", 40), "false", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = test.commit, test.dirty, test.fingerprint
			p, err := InspectDispatchEntryPlanPure(t.Context(), i)
			if err != nil || p.Identity != "" || p.Plan.ConfigSHA256 == "" || p.Plan.Admitted || p.Plan.ExecutionAuthority != "none" || !strings.Contains(strings.Join(p.Plan.Diagnostics, ","), "engine_identity_unverified") {
				t.Fatal("unverified build issued proof or lost honest diagnostics", p, err)
			}
			i.ExpectedIdentity = verified.Identity
			if _, err := InspectDispatchEntryPlanPure(t.Context(), i); err == nil {
				t.Fatal("unverified build accepted expected proof")
			}
			i.ExpectedIdentity = ""
		})
	}
}

func TestCaptureWorkflowClosureKeepsSharedDependenciesDirect(t *testing.T) {
	i := entryClosureFixture(t)
	root := i.Intent.Scope.OriginalRoot
	put(t, root, "workflows/target-child.yml", `on: {workflow_call: {inputs: {request: {type: string}}}}
jobs:
  native: {steps: [{uses: agent/run, with: {agent: target-agents, prompt: Review}}]}
  helper: {steps: [{uses: docker://alpine:3, with: {entrypoint: sh, args: target-helpers/run.sh}, files: [target-helpers]}]}
`)
	for n := range 128 {
		put(t, root, fmt.Sprintf("workflows/target-helpers/member-%03d", n), "captured helper member\n")
	}
	var workflow strings.Builder
	workflow.WriteString("on: {workflow_call: {}}\njobs:\n")
	for n := range 180 {
		name := fmt.Sprintf("workflows/shared-%03d.yml", n)
		put(t, root, name, "on: {workflow_call: {}}\njobs: {one: {uses: workflows/target-child.yml}, two: {uses: workflows/target-child.yml}}\n")
		fmt.Fprintf(&workflow, "  shared%d: {uses: %s}\n", n, name)
	}
	put(t, root, "workflows/fix.yml", workflow.String())
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	stored := 0
	for ref, files := range p.workflowFiles {
		stored += len(files)
		if strings.HasPrefix(ref, "workflows/shared-") && (len(files) != 1 || len(p.workflowCalls[ref]) != 1) {
			t.Fatal("cached repeated calls expanded shared dependency sets", ref, len(files), len(p.workflowCalls[ref]))
		}
	}
	if stored >= 400 {
		t.Fatal("direct dependency storage multiplied by shared call count", stored)
	}
	// Closure selection uses only retained provenance and immutable manifests.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	entries, err := p.workflowClosureEntries("workflows/fix.yml")
	if err != nil || len(entries) < 300 {
		t.Fatal("shared cached closure lost members or reread the installation", len(entries), err)
	}
}

func TestCaptureWorkflowClosureSharesDirectDirectoryProvenance(t *testing.T) {
	i, _ := entryPureFixture(t)
	root := i.Intent.Scope.OriginalRoot
	for n := range 3500 {
		put(t, root, fmt.Sprintf("workflows/shared-helpers/member-%04d", n), "helper\n")
	}
	if err := os.MkdirAll(filepath.Join(root, "workflows/shared-helpers/empty"), 0755); err != nil {
		t.Fatal(err)
	}
	// A similarly named descriptor resource must not enter the selected subtree.
	put(t, root, "workflows/shared-helpers-other/outside", "unrelated\n")
	put(t, root, "workflows/shared-native/reviewer.yaml", "name: reviewer\ndescription: Shared directory definition\ninstructions: Review\n")
	d, err := ReadDescriptor(root)
	if err != nil {
		t.Fatal(err)
	}
	d.Resources = append(d.Resources, "workflows/shared-helpers-other")
	writeDispatcherDescriptor(t, root, *d)
	var workflow strings.Builder
	workflow.WriteString("on: {workflow_call: {}}\njobs:\n")
	for n := range 180 {
		name := fmt.Sprintf("workflows/direct-%03d.yml", n)
		put(t, root, name, "on: {workflow_call: {}}\njobs: {helper: {steps: [{uses: docker://alpine:3, with: {entrypoint: sh, args: shared-helpers/member-0000}, files: [shared-helpers, shared-helpers]}]}, native: {steps: [{uses: agent/run, with: {agent: shared-native, prompt: Review}}]}}\n")
		fmt.Fprintf(&workflow, "  direct%d: {uses: %s}\n", n, name)
	}
	put(t, root, "workflows/fix.yml", workflow.String())
	descriptor, captured, err := loadCaptured(root)
	if err != nil {
		t.Fatal(err)
	}
	p, err := newCapturedPackage(descriptor, captured)
	if err != nil {
		t.Fatal(err)
	}
	for _, graph := range []struct {
		files, directories map[string]map[string]bool
	}{{captured.workflowFiles, captured.workflowDirectories}, {p.workflowFiles, p.workflowDirectories}} {
		memberships := 0
		for ref, files := range graph.files {
			memberships += len(files) + len(graph.directories[ref])
			if strings.HasPrefix(ref, "workflows/direct-") && (len(files) != 3 || !files["workflows/shared-native"] || !files["workflows/shared-native/reviewer.yaml"] || len(graph.directories[ref]) != 1 || !graph.directories[ref]["workflows/shared-helpers"]) {
				t.Fatal("direct directory members multiplied across declaring workflows", ref, len(files), len(graph.directories[ref]))
			}
		}
		t.Logf("180 direct directory users: %d retained direct/root memberships", memberships)
		if memberships >= 800 {
			t.Fatal("collector/captured provenance multiplied shared directory members", memberships)
		}
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	entries, err := p.workflowClosureEntries("workflows/fix.yml")
	if err != nil || len(entries) != 3500+2+180+1+2 {
		t.Fatal("direct shared directory closure lost exact captured membership", len(entries), err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Path, "workflows/shared-helpers-other") {
			t.Fatal("directory prefix admitted unrelated resource", entry.Path)
		}
	}
}

func TestDispatchEntryPurePendingRequiresStructuralBinding(t *testing.T) {
	savedCommit, savedDirty, savedFingerprint := buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint
	t.Cleanup(func() {
		buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = savedCommit, savedDirty, savedFingerprint
	})
	buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = strings.Repeat("a", 40), "false", strings.Repeat("b", 64)
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprint(rejected), func(t *testing.T) {
			i, _ := entryPureFixture(t)
			i.Intent.Inputs = map[string]any{"request": "prospective request"}
			for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
				put(t, root, "workflows/fix.yml", "on: {workflow_call: {inputs: {request: {type: string, required: true}}}}\njobs: {command: {steps: [{run: echo never-executed, shell: bash}]}, native: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: '${{ inputs.request }}'}}]}}\n")
				if rejected {
					put(t, root, "workflows/reviewer.yaml", "name: reviewer\ndescription: Review task\ninstructions: Review\ntool-policy: read-only\nreasoning-effort: high\n")
				}
			}
			original, err := Capture(i.Intent.Scope.OriginalRoot)
			if err != nil {
				t.Fatal(err)
			}
			derived, err := Capture(i.Intent.DerivedRoot)
			if err != nil {
				t.Fatal(err)
			}
			i.Intent.Scope.OriginalDigest, i.Intent.DerivedDigest = original.Digest(), derived.Digest()
			p, err := InspectDispatchEntryPlanPure(t.Context(), i)
			if err != nil {
				t.Fatal(err)
			}
			expected := "pending"
			if rejected {
				expected = "unsupported"
			}
			if p.Status != expected || !p.Plan.Pending || len(p.Plan.Boundaries) != 1 || p.Plan.Bound == rejected || p.Plan.Admitted || p.Identity == "" || p.Plan.Identity != "" || p.Plan.ExecutionAuthority != "none" {
				t.Fatal("runtime boundary concealed structural classification", p)
			}
			raw, _ := json.Marshal(p.Plan)
			if rejected && !strings.Contains(string(raw), "unsupported_definition_controls") {
				t.Fatal("mixed report lost native rejection", string(raw))
			}
		})
	}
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
