package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const installedWorkflowDispatcher = `import json
from pathlib import Path
def dispatch(context,engine):
    scope=context['scope']
    phase=json.loads((Path(scope['workspace'])/'phase.json').read_text())
    identity=engine.package_identity(root=scope['original_root']) if phase['operation'] not in ('lookup','status','gates') else {'digest':phase['digest']}
    workflow={'intent':{'scope':scope,'derived_root':scope['original_root'],'derived_digest':identity['digest'],'inputs':{},'secret_refs':{'github_token':'DISPATCH_HELPER_FIXTURE_REFERENCE'}},'expected_identity':phase.get('identity',''),'expected_pure_identity':phase.get('pure_identity','')}
    if phase.get('native_role'):workflow['native_role']=phase['native_role']
    operation=phase['operation']
    if operation=='pure':return engine.inspect_workflow_pure_v1(workflow=workflow)
    if operation=='inspect':return engine.inspect_workflow(workflow=workflow)
    if operation=='start':return engine.start_workflow(workflow=workflow)
    if operation=='lookup':return engine.lookup_workflow(workflow=workflow)
    if operation=='status':return engine.workflow_status(workflow=workflow,run_id=phase['run_id'])
    if operation=='gates':return engine.read_workflow_gates(workflow=workflow,run_id=phase['run_id'])
    raise ValueError('unsupported fixture operation')
`

func installedWorkflowPackage(t *testing.T, empty bool) string {
	t.Helper()
	source := t.TempDir()
	writePackage(t, source, "dispatch-workflow", "data", `on:
  workflow_call:
    secrets:
      github_token: {required: true}
jobs:
  parallel:
    uses: workflows/native.yml
    with: {label: '${{ item }}'}
    secrets: {github_token: '${{ secrets.github_token }}'}
    for-each:
      items: [one, two]
      key: '${{ item }}'
      concurrency: 2
  repeated:
    uses: workflows/native.yml
    with: {label: repeated}
    secrets: {github_token: '${{ secrets.github_token }}'}
    repeat:
      max-attempts: 2
      until: '${{ iteration.number == 2 }}'
  question:
    needs: [parallel, repeated]
    steps:
    - id: question
      uses: input/wait
      with:
        prompt: Complete this enclosing workflow?
        evidence-id: workflow-question
        payload: {purpose: workflow}
  completion:
    needs: question
    uses: workflows/helper.yml
    with:
      operation: completion
      payload: {exact: 9007199254740993}
    secrets:
      github_token: '${{ secrets.github_token }}'
`)
	d, err := plugins.ReadDescriptor(source)
	if err != nil {
		t.Fatal(err)
	}
	d.Skills[0].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
	encoded, _ := yaml.Marshal(d)
	helper, err := os.ReadFile(filepath.Join("..", "clirunner", "testdata", "captured-consumer", "helper.yml"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"plugin.yaml": encoded, "host/main.py": []byte(installedWorkflowDispatcher), "workflows/helper.yml": helper,
		"workflows/helpers/action.py": []byte("raise RuntimeError('unconfigured helper execution forbidden')\n"),
		"workflows/agents/leaf.yaml":  []byte("name: leaf\ndescription: Helper asset\ninstructions: Never executed\n"),
		"workflows/validator.yaml":    []byte("name: validator\ndescription: Native task\ninstructions: Return typed evidence\ntool-policy: read-only\n"),
		"workflows/native.yml":        []byte("on: {workflow_call: {inputs: {label: {type: string, required: true}}, secrets: {github_token: {required: true}}}}\njobs:\n  work:\n    steps:\n    - id: result\n      uses: agent/run\n      with:\n        agent: validator.yaml\n        prompt: validation\n        turns: 3\n        output: {format: json, repair-attempts: 0}\n"),
	}
	for name, data := range files {
		target := filepath.Join(source, name)
		if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(target, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if empty {
		main := filepath.Join(source, "workflows/main.yml")
		raw, err := os.ReadFile(main)
		if err != nil {
			t.Fatal(err)
		}
		raw = []byte(strings.ReplaceAll(strings.ReplaceAll(string(raw), "    with: {label: '${{ item }}'}\n", ""), "    with: {label: repeated}\n", ""))
		if err = os.WriteFile(main, raw, 0644); err != nil {
			t.Fatal(err)
		}
		native := filepath.Join(source, "workflows/native.yml")
		raw, err = os.ReadFile(native)
		if err != nil {
			t.Fatal(err)
		}
		raw = []byte(strings.Replace(string(raw), "inputs: {label: {type: string, required: true}}, ", "", 1))
		if err = os.WriteFile(native, raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(t.TempDir(), "dist")
	if _, err = plugins.Build(source, output, []string{"codex", "claude"}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(output, "dispatch-workflow", "plugins", "dispatch-workflow")
}

func TestDispatcherInstalledEnclosingWorkflowBindingAndRecovery(t *testing.T) {
	for _, empty := range []bool{false, true} {
		name := "typed-inputs"
		if empty {
			name = "empty-inputs"
		}
		t.Run(name, func(t *testing.T) { testDispatcherInstalledEnclosingWorkflow(t, empty) })
	}
}

func testDispatcherInstalledEnclosingWorkflow(t *testing.T, empty bool) {
	if buildinfo.Dirty != "false" || len(buildinfo.Commit) != 40 || len(buildinfo.SourceFingerprint) != 64 {
		t.Skip("requires recorded deterministic test binary metadata")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires deterministic node protocol fixture")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	installed := installedWorkflowPackage(t, empty)
	workspace := sessionWorkspace(t)
	// Ambient Codex remains configured; this bound main scope selects the admitted
	// Claude role without changing workspace configuration or definition controls.
	configPath := filepath.Join(workspace, "agents.yml")
	original, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	scoped := strings.Replace(string(original), "agent-runtime: native", "agent-runtime: codex", 1) + "  codex:\n    provider: codex-app-server\n    model: codex-model\n    authentication: {mode: native}\n"
	if err = os.WriteFile(configPath, []byte(scoped), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISPATCH_HELPER_FIXTURE_REFERENCE", "fixture-private-helper-token")
	boundary := &installedHelperBoundary{}
	// Startup revalidates every retained occurrence before exposing health. This
	// fixture has four occurrences and uses a bounded recovery allowance while
	// still failing immediately if Serve rejects any retained evidence.
	startController := func() (*Server, *Client, func()) {
		return startSessionControllerConfiguredDeadline(t, workspace, 30*time.Second, nil, boundary)
	}
	s, client, stop := startController()
	ensureCalls := 0
	ops := DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { ensureCalls++; return client.Call(ctx, "GET", "/health", nil, nil) })
	var bound plugins.DispatchSessionIntent
	originalInspect := ops.InspectPlan
	ops.InspectPlan = func(ctx context.Context, i plugins.DispatchSessionIntent) (*plugins.DispatchPlanEvidence, error) {
		bound = i
		return originalInspect(ctx, i)
	}
	phase := map[string]any{"native_role": "native"}
	invoke := func(operation string) (json.RawMessage, error) {
		phase["operation"] = operation
		raw, _ := json.Marshal(phase)
		if err := os.WriteFile(filepath.Join(workspace, "phase.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		return plugins.Dispatch(ctx, python, installed, workspace, "enclosing-original", "task", json.RawMessage(`{"request":"original workflow"}`), os.Stderr, ops)
	}
	raw, err := invoke("pure")
	if err != nil {
		t.Fatal(err)
	}
	var pure plugins.DispatchPurePlanEvidence
	if json.Unmarshal(raw, &pure) != nil || !pure.Bound || !pure.Pending {
		t.Fatal("enclosing pending graph not bound", string(raw))
	}
	phase["pure_identity"] = pure.Identity
	phase["digest"] = pure.DerivedPackageDigest
	raw, err = invoke("inspect")
	if err != nil {
		t.Fatal(err)
	}
	var plan plugins.DispatchPlanEvidence
	if json.Unmarshal(raw, &plan) != nil || !plan.Bound || plan.SelectionBinding != "actual-configured-runner" {
		t.Fatal("configured main not bound", string(raw))
	}
	phase["identity"] = plan.Identity
	// Selecting a different configured role cannot reuse this request's original
	// pure/configured binding, including when that role is otherwise configured.
	before := ensureCalls
	phase["native_role"] = "codex"
	if _, err = invoke("start"); err == nil || ensureCalls != before || boundary.executions() != 0 {
		t.Fatal("role drift reached effects", err, ensureCalls, boundary.executions())
	}
	phase["native_role"] = "native"
	// A changed actual configuration/controller must not replace the pure A plan.
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if err = os.WriteFile(configPath, []byte(strings.Replace(string(config), "configured-model", "replacement-model", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	s, client, stop = startController()
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { ensureCalls++; return client.Call(ctx, "GET", "/health", nil, nil) })
	before = ensureCalls
	if _, err = invoke("start"); err == nil || ensureCalls != before || boundary.executions() != 0 {
		t.Fatal("A-to-B drift reached effects", err, ensureCalls, boundary.executions())
	}
	stop()
	if err = os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	s, client, stop = startController()
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	start := ops.StartSession
	starts := 0
	ops.StartSession = func(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
		starts++
		_, err := start(ctx, i)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("lost workflow acknowledgement")
	}
	if _, err = invoke("start"); err == nil || starts != 1 {
		t.Fatal("lost start was not retained", err, starts)
	}
	raw, err = invoke("lookup")
	if err != nil {
		t.Fatal(err)
	}
	var lookup struct {
		Found    bool                          `json:"found"`
		Retained *workflows.DispatchProjection `json:"retained"`
	}
	if json.Unmarshal(raw, &lookup) != nil || !lookup.Found || lookup.Retained.Provenance.RequestID != "enclosing-original" || lookup.Retained.Provenance.AdmissionRequestID() != "enclosing-original" || lookup.Retained.Provenance.Purpose != "workflow" || lookup.Retained.Provenance.CorrelationKey != "" || lookup.Retained.Provenance.NativeRole != "native" {
		t.Fatal("enclosing root identity missing", string(raw))
	}
	runID := lookup.Retained.RunID
	phase["run_id"] = runID
	phase["digest"] = lookup.Retained.Package.Digest
	awaitDispatcherSessionStatus(t, client, runID, workflows.RunStatusWaiting)
	raw, err = invoke("status")
	if err != nil {
		t.Fatal(err)
	}
	var status workflows.DispatchWorkflowStatus
	if json.Unmarshal(raw, &status) != nil || status.Terminal || status.Succeeded {
		t.Fatal("waiting root claimed completion", string(raw))
	}
	raw, err = invoke("gates")
	if err != nil {
		t.Fatal(err)
	}
	var gates workflows.DispatchGateProjection
	if json.Unmarshal(raw, &gates) != nil || len(gates.Gates) != 1 || gates.Gates[0].OriginID != runID {
		t.Fatal("original main gate missing", string(raw))
	}
	answer := workflows.ExternalInputAnswer{AnswerID: "workflow-answer", EvidenceID: "workflow-question", Value: json.RawMessage(`true`)}
	if err = client.Call(t.Context(), "POST", fmt.Sprintf("/runs/%s/inputs/%s/answer", runID, gates.Gates[0].ID), answer, new(workflows.ExternalInputGate)); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, runID, workflows.RunStatusSucceeded)
	raw, err = invoke("status")
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(raw, &status) != nil || !status.Terminal || !status.Succeeded || status.PlanIdentity != plan.Identity || boundary.executions() != 1 {
		t.Fatal("helper-completed root missing", string(raw), boundary.executions())
	}
	effects, err := os.ReadFile(filepath.Join(workspace, "provider-effects"))
	if err != nil || strings.Count(string(effects), "effect\n") != 4 {
		t.Fatal("repeated/parallel work changed", string(effects), err)
	}
	for _, secret := range []string{"fixture-private-helper-token", "DISPATCH_HELPER_FIXTURE_REFERENCE", "structured", "snapshot", "configured-model"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("root status leaked private data", secret, string(raw))
		}
	}
	// Restart/reopen reconcile the same root and never replay native/helper effects.
	stop()
	s, client, stop = startController()
	defer stop()
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	raw, err = invoke("start")
	if err != nil {
		t.Fatal(err)
	}
	var retained workflows.DispatchProjection
	if json.Unmarshal(raw, &retained) != nil || retained.RunID != runID || boundary.executions() != 1 {
		t.Fatal("restart replaced enclosing workflow", string(raw), boundary.executions())
	}
	// Retained comparisons reject changed pure identities without recapturing files.
	changed := bound
	changed.ExpectedIdentity = plan.Identity
	changed.ExpectedPureIdentity = strings.Repeat("f", 64)
	if _, err = ops.LookupSession(t.Context(), changed); err == nil {
		t.Fatal("lookup accepted different original pure identity")
	}
	phase["run_id"] = strings.Repeat("b", 32)
	if _, err = invoke("status"); err == nil {
		t.Fatal("unrelated root was readable")
	}
	if _, err = invoke("gates"); err == nil {
		t.Fatal("unrelated root gates were readable")
	}
	phase["run_id"] = runID
	if err = os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	raw, err = invoke("status")
	if err != nil {
		t.Fatal("owned status consulted removed configuration", err)
	}
	if err = os.RemoveAll(installed); err != nil {
		t.Fatal(err)
	}
	bound.ExpectedIdentity = plan.Identity
	bound.ExpectedPureIdentity = pure.Identity
	owned, err := ops.WorkflowStatus(t.Context(), plugins.DispatchSessionRead{Session: bound, RunID: runID})
	if err != nil || !owned.Succeeded {
		t.Fatal("owned status consulted removed installation", owned, err)
	}
	effects, err = os.ReadFile(filepath.Join(workspace, "provider-effects"))
	if err != nil || strings.Count(string(effects), "effect\n") != 4 || boundary.executions() != 1 {
		t.Fatal("recovery replayed effects", string(effects), err, boundary.executions())
	}
}
