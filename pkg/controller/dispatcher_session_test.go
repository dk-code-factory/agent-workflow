package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/development"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const installedSessionDispatcher = `import json
from pathlib import Path
def dispatch(context,engine):
    scope=context['scope']
    phase=json.loads((Path(scope['workspace'])/'phase.json').read_text())
    identity=engine.package_identity(root=scope['original_root'])
    session={'intent':{'scope':scope,'derived_root':scope['original_root'],'derived_digest':identity['digest'],'inputs':phase.get('inputs',{'mode':phase['purpose']})},'correlation_key':phase['correlation_key'],'purpose':phase['purpose'],'result_workflow':'workflows/main.yml','result_job':phase.get('result_job','work'),'result_step':'result','expected_identity':phase.get('identity','')}
    if 'native_role' in phase:session['native_role']=phase['native_role']
    if phase.get('secret_refs'):session['intent']['secret_refs']=phase['secret_refs']
    if phase.get('pure_identity'):session['expected_pure_identity']=phase['pure_identity']
    operation=phase['operation']
    if operation=='pure':return engine.inspect_plan_pure_v1(session=session)
    if operation=='inspect':return engine.inspect_plan(session=session)
    if operation=='start':return engine.start_session(session=session)
    if operation=='lookup':return engine.lookup_session(session=session)
    if operation=='result':return engine.session_result(session=session,run_id=phase['run_id'])
    if operation=='gates':return engine.read_gates(session=session,run_id=phase['run_id'])
    raise ValueError('unsupported fixture operation')
`

// This deterministic provider speaks the locked SDK protocol, checks the exact
// admitted read-only ceiling, and forges a model tool_policy value deliberately.
// The actual clirunner and controller must replace it with their own receipt.
const dispatchSDKFixture = `import fs from 'node:fs';
import readline from 'node:readline';
const send=x=>console.log(JSON.stringify({version:2,...x}));
send({type:'hello',provider_version:'claude-agent-sdk@0.3.332'});
const lines=readline.createInterface({input:process.stdin});
lines.once('line',line=>{
 const q=JSON.parse(line);
 if(q.type!=='turn_start'||JSON.stringify(q.tools)!=='["Read"]'||q.task_policy.mode!=='read-only')process.exit(71);
 fs.appendFileSync('provider-effects','effect\n');
 send({type:'progress',data:{type:'native_task_policy',policy:q.task_policy,formatting_tool:q.schema!==null}});
 const value=q.prompt.includes('configuration')?{configured:true,chosen_model:'MODEL_FORGED'}:{validator:'fixture-validator',verdict:'accepted'};
 send({type:'result',status:'succeeded',session_id:q.session_id||'fixture-session',outputs:{text:JSON.stringify(value),structured:value,tool_policy:{grant:{mode:'MODEL_FORGED'}},model:'MODEL_FORGED'}});
 lines.close();process.stdin.destroy();
});
`

func installedSessionPackage(t *testing.T, definitions ...string) string {
	t.Helper()
	source := t.TempDir()
	workflow := `on:
  workflow_call:
    inputs:
      mode: {type: string, required: true}
jobs:
  work:
    steps:
      - id: result
        if: "${{ inputs.mode != 'clarification' }}"
        uses: agent/run
        with:
          agent: validator.yaml
          prompt: '${{ inputs.mode }}'
          turns: 3
          output: {format: json, repair-attempts: 0}
      - id: question
        if: "${{ inputs.mode == 'clarification' }}"
        uses: input/wait
        with:
          prompt: Which configuration?
          evidence-id: original-question
          payload: {options: [one, two]}
`
	if len(definitions) > 1 {
		workflow = definitions[1]
	}
	writePackage(t, source, "dispatch-bound", "data", workflow)
	d, err := plugins.ReadDescriptor(source)
	if err != nil {
		t.Fatal(err)
	}
	d.Skills[0].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
	encoded, _ := yaml.Marshal(d)
	definition := "name: fixture-validator\ndescription: Validate configuration\ninstructions: Return typed evidence\ntool-policy: read-only\n"
	if len(definitions) > 0 {
		definition = definitions[0]
	}
	for name, data := range map[string][]byte{"plugin.yaml": encoded, "host/main.py": []byte(installedSessionDispatcher), "workflows/validator.yaml": []byte(definition)} {
		target := filepath.Join(source, name)
		if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(target, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(t.TempDir(), "dist")
	_, err = plugins.Build(source, output, []string{"codex", "claude"})
	if err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(output, "dispatch-bound", "plugins", "dispatch-bound")
	if _, err = plugins.Capture(installed); err != nil {
		t.Fatal(err)
	}
	return installed
}

func startSessionController(t *testing.T, workspace string, boundaries ...workflows.ExecutionBoundary) (*Server, *Client, func()) {
	t.Helper()
	return startSessionControllerConfigured(t, workspace, nil, boundaries...)
}

func startSessionControllerConfigured(t *testing.T, workspace string, configure func(*workflows.Executor), boundaries ...workflows.ExecutionBoundary) (*Server, *Client, func()) {
	t.Helper()
	return startSessionControllerConfiguredDeadline(t, workspace, 5*time.Second, configure, boundaries...)
}

func startSessionControllerConfiguredDeadline(t *testing.T, workspace string, timeout time.Duration, configure func(*workflows.Executor), boundaries ...workflows.ExecutionBoundary) (*Server, *Client, func()) {
	t.Helper()
	cfg, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
	if err != nil {
		t.Fatal(err)
	}
	runner := &clirunner.Runner{Config: cfg, Workspace: workspace}
	store, err := workflows.OpenSQLite(filepath.Join(workspace, ".agent-workflow"))
	if err != nil {
		t.Fatal(err)
	}
	slots := make(chan struct{}, 4)
	workers := &workflows.WorkerManager{Store: store, Slots: slots, Factory: func(ctx context.Context, run, role string, requested []string) (workflows.SessionRunner, []string, map[string]string, error) {
		_, snap, err := store.Load(ctx, run)
		if err != nil {
			return nil, nil, nil, err
		}
		var captured clirunner.Config
		if err = json.Unmarshal(snap.Roles, &captured); err != nil {
			return nil, nil, nil, err
		}
		agent := captured.Agents[role]
		if requested != nil {
			agent.Tools = append([]string{}, requested...)
			captured.Agents[role] = agent
		}
		return &clirunner.Runner{Config: captured, Workspace: workspace}, agent.Tools, nil, nil
	}}
	if err = workers.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	e := &workflows.Executor{WorkspaceDir: workspace, Store: store, Agents: runner, Workers: workers, Slots: slots, MaxParallel: 4, BeforeFinalize: workers.StopRun}
	// Match the installed CLI's ambient development adapter. Captured sessions
	// retain the original controller/worker/capacity configuration.
	e.Actions = &development.Runtime{Root: workspace, Store: store, Policy: cfg.Publication}
	e.ActionFactory = func(raw json.RawMessage) (workflows.ActionRunner, error) {
		var cfg clirunner.Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, err
		}
		return &development.Runtime{Root: workspace, Store: store, Policy: cfg.Publication}, nil
	}
	if len(boundaries) > 0 {
		e.Boundary = boundaries[0]
	}
	e.RoleRunner = runner.RunnerForRoles
	if configure != nil {
		configure(e)
	}
	s := &Server{Dir: store.Dir, Store: store, Executor: e, Workers: workers}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("session controller stop deadline")
			}
			store.Close()
		})
	}
	t.Cleanup(stop)
	client := NewClient(store.Dir)
	started := time.Now()
	deadline := started.Add(timeout)
	for client.Call(ctx, "GET", "/health", nil, nil) != nil {
		select {
		case err := <-done:
			done <- err // Preserve the terminal result for cleanup.
			t.Fatalf("session controller startup failed: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("session controller startup deadline after %s while Serve remained active", timeout)
		}
		time.Sleep(time.Millisecond)
	}
	if elapsed := time.Since(started); elapsed >= 5*time.Second {
		t.Logf("session controller became ready after %s", elapsed)
	}
	return s, client, stop
}

func sessionWorkspace(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(filepath.Join(workspace, ".agent-workflow/assets"), func(name string, e fs.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(name, 0700)
			}
			return err
		})
	})
	for name, data := range map[string]string{
		"agents.yml":        "agent-runtime: native\nagents:\n  native:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: configured-model\n    tools: [Read, Bash]\n    authentication: {mode: native, credential-env: DISPATCH_FIXTURE_TOKEN}\n",
		"bridge/bridge.mjs": dispatchSDKFixture,
		"bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json": `{"version":"0.3.332"}`,
	} {
		p := filepath.Join(workspace, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DISPATCH_FIXTURE_TOKEN", "deterministic-placeholder-no-service")
	return workspace
}

func TestDispatcherInstalledBoundSessionsResultsAndGates(t *testing.T) {
	if buildinfo.Dirty != "false" || len(buildinfo.Commit) != 40 || len(buildinfo.SourceFingerprint) != 64 {
		t.Skip("requires recorded test binary metadata; no provider or publication calls")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("deterministic protocol fixture requires node")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	installed := installedSessionPackage(t)
	workspace := sessionWorkspace(t)
	s, client, stop := startSessionController(t, workspace)
	ensure := func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) }
	ops := DispatcherSessionOperations(s.Dir, workspace, ensure)
	sessions := map[string]plugins.DispatchSessionIntent{}
	inspectPlan := ops.InspectPlan
	ops.InspectPlan = func(ctx context.Context, i plugins.DispatchSessionIntent) (*plugins.DispatchPlanEvidence, error) {
		sessions[i.Purpose] = i
		return inspectPlan(ctx, i)
	}
	phase := map[string]any{}
	pureIdentities := map[string]string{}
	dispatch := func(operation, purpose, key, identity, run string) (json.RawMessage, error) {
		pureIdentity := ""
		if key == purpose {
			pureIdentity = pureIdentities[purpose]
		}
		phase = map[string]any{"operation": operation, "purpose": purpose, "correlation_key": key, "identity": identity, "run_id": run, "pure_identity": pureIdentity}
		raw, _ := json.Marshal(phase)
		if err := os.WriteFile(filepath.Join(workspace, "phase.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return plugins.Dispatch(t.Context(), python, installed, workspace, "enclosing-original", "task", json.RawMessage(`{"request":"original"}`), os.Stderr, ops)
	}
	handles := map[string]string{}
	identities := map[string]string{}
	expectedStructured := map[string]json.RawMessage{
		"validation":    json.RawMessage(`{"validator":"fixture-validator","verdict":"accepted"}`),
		"configuration": json.RawMessage(`{"configured":true,"chosen_model":"MODEL_FORGED"}`),
	}
	for _, purpose := range []string{"validation", "configuration", "clarification"} {
		pureRaw, err := dispatch("pure", purpose, purpose, "", "")
		var pure plugins.DispatchPurePlanEvidence
		if err != nil || json.Unmarshal(pureRaw, &pure) != nil || !pure.Bound || pure.SelectionBinding != "captured-config-only" {
			t.Fatal("pure session binding missing", string(pureRaw), err)
		}
		pureIdentities[purpose] = pure.Identity
		evidence, err := dispatch("inspect", purpose, purpose, "", "")
		if err != nil {
			t.Fatal(purpose, err)
		}
		var plan plugins.DispatchPlanEvidence
		if err = json.Unmarshal(evidence, &plan); err != nil || !plan.Bound || plan.Identity == "" || plan.SelectedRole != "native" || plan.SelectionBinding != "actual-configured-runner" || plan.ExecutionAuthority != "none" || plan.LiveConformance != "not_checked" {
			t.Fatal("unbound installed plan", string(evidence), err)
		}
		if strings.Contains(string(evidence), "credential") || strings.Contains(string(evidence), "bridge.mjs") {
			t.Fatal("plan exposed provider configuration", string(evidence))
		}
		identities[purpose] = plan.Identity
		captured := sessions[purpose]
		captured.ExpectedIdentity = plan.Identity
		sessions[purpose] = captured
		missing, err := dispatch("lookup", purpose, purpose, plan.Identity, "")
		if err != nil || string(missing) != `{"found":false}` {
			t.Fatal("missing lookup changed", string(missing), err)
		}
		original := ops.StartSession
		if purpose == "validation" {
			ops.StartSession = func(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
				_, err := original(ctx, i)
				if err != nil {
					return nil, err
				}
				return nil, errors.New("lost acknowledgement after admission")
			}
		}
		started, err := dispatch("start", purpose, purpose, plan.Identity, "")
		ops.StartSession = original
		if purpose == "validation" {
			if err == nil {
				t.Fatal("acknowledgement-loss fixture did not fail")
			}
			retained, e := dispatch("lookup", purpose, purpose, plan.Identity, "")
			if e != nil {
				t.Fatal(e)
			}
			var found struct {
				Retained workflows.DispatchProjection `json:"retained"`
			}
			if json.Unmarshal(retained, &found) != nil {
				t.Fatal(string(retained))
			}
			handles[purpose] = found.Retained.RunID
		} else {
			if err != nil {
				t.Fatal(purpose, err)
			}
			var p workflows.DispatchProjection
			if json.Unmarshal(started, &p) != nil {
				t.Fatal(string(started))
			}
			handles[purpose] = p.RunID
		}
		status := workflows.RunStatusSucceeded
		if purpose == "clarification" {
			status = workflows.RunStatusWaiting
		}
		awaitDispatcherSessionStatus(t, client, handles[purpose], status)
		if purpose != "clarification" {
			retained, _, err := s.Store.Load(t.Context(), handles[purpose])
			if err != nil {
				t.Fatal(err)
			}
			retained.Outputs = map[string]any{"unrelated_private_output": "PRIVATE_FULL_RUN_OUTPUT"}
			if err = s.Store.Save(t.Context(), retained); err != nil {
				t.Fatal(err)
			}
			raw, e := dispatch("result", purpose, purpose, plan.Identity, handles[purpose])
			if e != nil {
				t.Fatal(purpose, e)
			}
			var result workflows.DispatchSessionResult
			if json.Unmarshal(raw, &result) != nil || !result.Ready || result.Policy == nil || result.Policy.Grant.Mode != "read-only" || result.Policy.TaskAttemptID == "" || result.Model != "configured-model" || result.DefinitionName != "fixture-validator" || len(result.DefinitionSHA256) != 64 || result.TaskAttemptID != result.Policy.TaskAttemptID || result.InvocationID != result.Policy.InvocationID {
				t.Fatal("native result/evidence missing", string(raw))
			}
			if !workflows.JSONValuesEqual(result.Structured, expectedStructured[purpose]) {
				t.Fatalf("%s structured result changed: got %s, want %s", purpose, result.Structured, expectedStructured[purpose])
			}
			if strings.Contains(string(raw), "PRIVATE_FULL_RUN_OUTPUT") || strings.Contains(string(raw), `"text":`) || strings.Contains(string(raw), `"outputs":`) {
				t.Fatal("session result exposed full run/provider output", string(raw))
			}
			if strings.Contains(string(raw), "MODEL_FORGED") && purpose == "validation" {
				t.Fatal("model forged independent evidence", string(raw))
			}
		}
	}
	if handles["validation"] == handles["configuration"] || handles["configuration"] == handles["clarification"] {
		t.Fatal("subsidiary sessions collapsed")
	}
	gateRaw, err := dispatch("gates", "clarification", "clarification", identities["clarification"], handles["clarification"])
	if err != nil {
		t.Fatal(err)
	}
	var gates workflows.DispatchGateProjection
	if json.Unmarshal(gateRaw, &gates) != nil || len(gates.Gates) != 1 || gates.Gates[0].State != "pending" || gates.Gates[0].Prompt != "Which configuration?" {
		t.Fatal("original gate missing", string(gateRaw))
	}
	originalGate := gates.Gates[0]
	answer := workflows.ExternalInputAnswer{AnswerID: "original-answer", EvidenceID: "original-question", Value: json.RawMessage(`"one"`)}
	var accepted workflows.ExternalInputGate
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err = client.Call(t.Context(), "POST", fmt.Sprintf("/runs/%s/inputs/%s/answer", handles["clarification"], gates.Gates[0].ID), answer, &accepted); err != nil {
			t.Fatal(err)
		}
		raw, err := dispatch("gates", "clarification", "clarification", identities["clarification"], handles["clarification"])
		if err != nil {
			t.Fatal(err)
		}
		var observed workflows.DispatchGateProjection
		if json.Unmarshal(raw, &observed) != nil || len(observed.Gates) != 1 || observed.Gates[0].State != "accepted" || observed.Gates[0].Answer == nil || observed.Gates[0].Answer.AnswerID != "original-answer" {
			t.Fatal("accepted gate not retained", string(raw))
		}
		if observed.Gates[0].ID != originalGate.ID || observed.Gates[0].OriginID != originalGate.OriginID || observed.Gates[0].RunID != originalGate.RunID || observed.Gates[0].EvidenceID != answer.EvidenceID || !workflows.JSONValuesEqual(observed.Gates[0].Answer, answer) {
			t.Fatal("accepted gate identity or submitted answer changed", string(raw))
		}
	}()
	awaitDispatcherSessionStatus(t, client, handles["clarification"], workflows.RunStatusSucceeded)
	stop()
	s, client, stop = startSessionController(t, workspace)
	defer stop()
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	for _, purpose := range []string{"validation", "configuration", "clarification"} {
		raw, err := dispatch("start", purpose, purpose, identities[purpose], "")
		if err != nil {
			t.Fatal("reopen/restart reconciliation", purpose, err)
		}
		var p workflows.DispatchProjection
		if json.Unmarshal(raw, &p) != nil || p.RunID != handles[purpose] {
			t.Fatal("reopen replaced session", string(raw))
		}
	}
	gateRaw, err = dispatch("gates", "clarification", "clarification", identities["clarification"], handles["clarification"])
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(gateRaw, &gates) != nil || len(gates.Gates) != 1 || gates.Gates[0].State != "consumed" || gates.Gates[0].Answer == nil || gates.Gates[0].Answer.AnswerID != "original-answer" {
		t.Fatal("retained consumed gate changed", string(gateRaw))
	}
	if gates.Gates[0].ID != originalGate.ID || gates.Gates[0].OriginID != originalGate.OriginID || gates.Gates[0].RunID != originalGate.RunID || gates.Gates[0].EvidenceID != answer.EvidenceID || !workflows.JSONValuesEqual(gates.Gates[0].Answer, answer) {
		t.Fatal("consumed gate identity or submitted answer changed after restart", string(gateRaw))
	}
	effects, _ := os.ReadFile(filepath.Join(workspace, "provider-effects"))
	if string(effects) != "effect\neffect\n" {
		t.Fatal("reconciliation dispatched/replenished turns", string(effects))
	}
	runs, err := s.Store.List(t.Context())
	if err != nil || len(runs) != 3 {
		t.Fatal("reconciliation admitted replacement runs", len(runs), err)
	}
	for _, purpose := range []string{"validation", "configuration"} {
		workers, err := s.Workers.List(t.Context(), handles[purpose])
		if err != nil || len(workers) != 1 || workers[0].Remaining != 2 {
			t.Fatal("retained native budget changed", workers, err)
		}
	}
	// Actual retained reads reject another session's run and enclosing request.
	if _, err = ops.ReadGates(t.Context(), plugins.DispatchSessionRead{Session: sessions["clarification"], RunID: handles["validation"]}); err == nil {
		t.Fatal("foreign gate run accepted")
	}
	if _, err = ops.SessionResult(t.Context(), plugins.DispatchSessionRead{Session: sessions["validation"], RunID: handles["configuration"]}); err == nil {
		t.Fatal("foreign native result run accepted")
	}
	foreign := sessions["clarification"]
	foreign.Intent.Scope.RequestID = "unrelated-original"
	if _, err = ops.ReadGates(t.Context(), plugins.DispatchSessionRead{Session: foreign, RunID: handles["clarification"]}); err == nil {
		t.Fatal("foreign enclosing request read accepted")
	}
	// Retained reads bootstrap the stored engine without current config sources.
	configFile := filepath.Join(workspace, "agents.yml")
	if err = os.Rename(configFile, configFile+".held"); err != nil {
		t.Fatal(err)
	}
	_, readErr := ops.ReadGates(t.Context(), plugins.DispatchSessionRead{Session: sessions["clarification"], RunID: handles["clarification"]})
	restoreErr := os.Rename(configFile+".held", configFile)
	if readErr != nil || restoreErr != nil {
		t.Fatal("retained gate read consulted current config", readErr, restoreErr)
	}
	// Every changed identity is rejected before another native turn or run.
	for name, change := range map[string]func(*plugins.DispatchSessionIntent){
		"inputs":            func(i *plugins.DispatchSessionIntent) { i.Intent.Inputs = map[string]any{"mode": "configuration"} },
		"workflow":          func(i *plugins.DispatchSessionIntent) { i.ResultWorkflow = "workflows/other.yml" },
		"capture":           func(i *plugins.DispatchSessionIntent) { i.ExpectedIdentity = strings.Repeat("f", 64) },
		"package":           func(i *plugins.DispatchSessionIntent) { i.Intent.DerivedDigest = strings.Repeat("f", 64) },
		"source":            func(i *plugins.DispatchSessionIntent) { i.Intent.Scope.OriginalDigest = strings.Repeat("f", 64) },
		"host":              func(i *plugins.DispatchSessionIntent) { i.Intent.Scope.HostDigest = strings.Repeat("f", 64) },
		"workspace":         func(i *plugins.DispatchSessionIntent) { i.Intent.Scope.Workspace = t.TempDir() },
		"enclosing request": func(i *plugins.DispatchSessionIntent) { i.Intent.Scope.RequestID = "unrelated-original" },
	} {
		changed := sessions["validation"]
		change(&changed)
		if _, err := ops.StartSession(t.Context(), changed); err == nil {
			t.Fatal("changed binding accepted", name)
		}
	}
	configPath := filepath.Join(workspace, "agents.yml")
	originalConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(configPath, []byte(strings.Replace(string(originalConfig), "configured-model", "replacement-model", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = ops.StartSession(t.Context(), sessions["validation"]); err == nil {
		t.Fatal("changed current capture accepted stale plan identity")
	}
	if err = os.WriteFile(configPath, originalConfig, 0600); err != nil {
		t.Fatal(err)
	}
	if runs, err = s.Store.List(t.Context()); err != nil || len(runs) != 3 {
		t.Fatal("changed binding admitted work", len(runs), err)
	}
	effects, _ = os.ReadFile(filepath.Join(workspace, "provider-effects"))
	if string(effects) != "effect\neffect\n" {
		t.Fatal("rejected binding performed effects", string(effects))
	}

	// Both the transport and controller reservation survive an unresolved start.
	for _, phase := range []string{"transport", "admission"} {
		held := sessions["clarification"]
		held.CorrelationKey = "uncertain-" + phase
		held.ExpectedIdentity = ""
		held.ExpectedPureIdentity = ""
		evidence, err := ops.InspectPlan(t.Context(), held)
		if err != nil || !evidence.Bound {
			t.Fatal("hold plan", evidence, err)
		}
		held.ExpectedIdentity = evidence.Identity
		if err = plugins.ReserveDispatchSessionStart(s.Dir, phase, held); err != nil {
			t.Fatal(err)
		}
		if _, err = ops.StartSession(t.Context(), held); err == nil {
			t.Fatal("unresolved start was replayed", phase)
		}
		reopened := DispatcherSessionOperations(s.Dir, workspace, ensure)
		if _, err = reopened.LookupSession(t.Context(), held); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("unresolved admission no longer missing", err)
		}
		if _, err = reopened.StartSession(t.Context(), held); err == nil {
			t.Fatal("reopened unresolved start was replayed", phase)
		}
	}
	// A gate read needs no answer operation and retains canceled/replaced states.
	for _, state := range []string{"canceled", "replaced"} {
		key := "clarification-" + state
		evidence, err := dispatch("inspect", "clarification", key, "", "")
		if err != nil {
			t.Fatal(err)
		}
		var plan plugins.DispatchPlanEvidence
		if json.Unmarshal(evidence, &plan) != nil || !plan.Bound {
			t.Fatal(string(evidence))
		}
		raw, err := dispatch("start", "clarification", key, plan.Identity, "")
		if err != nil {
			t.Fatal(err)
		}
		var p workflows.DispatchProjection
		if json.Unmarshal(raw, &p) != nil {
			t.Fatal(string(raw))
		}
		awaitDispatcherSessionStatus(t, client, p.RunID, workflows.RunStatusWaiting)
		raw, err = dispatch("gates", "clarification", key, plan.Identity, p.RunID)
		if err != nil {
			t.Fatal(err)
		}
		var observed workflows.DispatchGateProjection
		if json.Unmarshal(raw, &observed) != nil || len(observed.Gates) != 1 {
			t.Fatal(string(raw))
		}
		if state == "canceled" {
			if err = client.Call(t.Context(), "POST", "/runs/"+p.RunID+"/cancel", nil, nil); err != nil {
				t.Fatal(err)
			}
		} else {
			// No replacement writer is exposed by this bridge. Model a retained replaced
			// lifecycle record while preserving its immutable request fingerprint.
			gate := observed.Gates[0]
			gate.State = "replaced"
			gate.History = append(gate.History, workflows.ExternalInputObservation{State: "replaced", Generation: gate.Generation, Time: time.Now().UTC()})
			encoded, _ := json.Marshal(gate)
			db, err := sql.Open("sqlite", filepath.Join(s.Dir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("UPDATE input_gates SET state=?,record=? WHERE id=?", state, encoded, gate.ID)
			db.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		raw, err = dispatch("gates", "clarification", key, plan.Identity, p.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if json.Unmarshal(raw, &observed) != nil || len(observed.Gates) != 1 || observed.Gates[0].State != state || observed.Gates[0].Prompt != "Which configuration?" {
			t.Fatal("terminal gate state changed", state, string(raw))
		}
	}

}

// The installed package still reaches the actual clirunner and durable action
// journal. Only the container effects use this explicit identity-bound fixture;
// unconfigured commands fail rather than falling through to a host runtime.
type installedHelperBoundary struct {
	mu     sync.Mutex
	phases []string
}

func (*installedHelperBoundary) NativePlanBoundaryIdentity() string {
	return "installed-controller-container-fixture-v1"
}
func (*installedHelperBoundary) CheckPolicy(runtimeexec.Policy) error                  { return nil }
func (*installedHelperBoundary) CheckDefinitions(map[string]*workflows.Workflow) error { return nil }
func (*installedHelperBoundary) RunCommand(context.Context, workflows.CommandRequest) (map[string]any, error) {
	return nil, errors.New("unexpected command escaped structured helper fixture")
}
func (b *installedHelperBoundary) RunContainerAction(_ context.Context, request workflows.ContainerActionRequest) (workflows.ContainerActionResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.phases = append(b.phases, request.Phase)
	valid := true
	response := workflows.ContainerActionResponse{Protocol: workflows.ContainerActionV1, Phase: request.Phase, Capabilities: []string{"bindings", "execute", "validate_checkpoint", "reconcile"}, ReadOnlyPhases: []string{"bindings", "validate_checkpoint", "reconcile"}, Bindings: json.RawMessage(`{"resource":"installed-captured-helper"}`), Valid: &valid}
	if request.Phase == "execute" {
		if !strings.Contains(string(request.Input), "9007199254740993") {
			return response, fmt.Errorf("helper input lost captured integer: %s", request.Input)
		}
		response.Result = workflows.ActionValue{Output: json.RawMessage(`{"result":"captured"}`), Evidence: json.RawMessage(`{"retained":true}`), Receipt: json.RawMessage(`{"operation":"installed-fixture"}`)}
	}
	if request.Phase == "reconcile" {
		response.Outcome = "unknown"
	}
	return response, nil
}
func (b *installedHelperBoundary) executions() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, phase := range b.phases {
		if phase == "execute" {
			n++
		}
	}
	return n
}

func installedHelperPackage(t *testing.T) string {
	t.Helper()
	source := t.TempDir()
	helper, err := os.ReadFile(filepath.Join("..", "clirunner", "testdata", "captured-consumer", "helper.yml"))
	if err != nil {
		t.Fatal(err)
	}
	writePackage(t, source, "dispatch-helper", "data", `on:
  workflow_call:
    inputs:
      mode: {type: string, required: true}
    secrets:
      github_token: {required: true}
jobs:
  prepare:
    uses: workflows/helper.yml
    with:
      operation: inspect
      payload: {exact: 9007199254740993}
    secrets:
      github_token: '${{ secrets.github_token }}'
  configure:
    needs: prepare
    steps:
      - id: result
        uses: agent/run
        with:
          agent: validator.yaml
          prompt: configuration
          turns: 3
          output: {format: json, repair-attempts: 0}
`)
	descriptor, err := plugins.ReadDescriptor(source)
	if err != nil {
		t.Fatal(err)
	}
	descriptor.Skills[0].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
	encoded, _ := yaml.Marshal(descriptor)
	for name, data := range map[string][]byte{
		"plugin.yaml": encoded, "host/main.py": []byte(installedSessionDispatcher),
		"workflows/helper.yml":        helper,
		"workflows/helpers/action.py": []byte("raise RuntimeError('unconfigured helper execution is forbidden')\n"),
		"workflows/agents/leaf.yaml":  []byte("name: leaf\ndescription: Captured helper asset\ninstructions: Never invoked directly\n"),
		"workflows/validator.yaml":    []byte("name: validator\ndescription: Validate configuration\ninstructions: Return configuration evidence\ntool-policy: read-only\n"),
	} {
		target := filepath.Join(source, name)
		if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(target, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(t.TempDir(), "dist")
	if _, err = plugins.Build(source, output, []string{"codex", "claude"}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(output, "dispatch-helper", "plugins", "dispatch-helper")
}

func TestDispatcherInstalledHelperEnvelopeUsesActualController(t *testing.T) {
	if buildinfo.Dirty != "false" || len(buildinfo.Commit) != 40 || len(buildinfo.SourceFingerprint) != 64 {
		t.Skip("requires recorded deterministic test binary metadata")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("deterministic protocol fixture requires node")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	installed := installedHelperPackage(t)
	workspace := sessionWorkspace(t)
	boundary := &installedHelperBoundary{}
	t.Setenv("DISPATCH_HELPER_FIXTURE_REFERENCE", "fixture-private-helper-token")
	s, client, stop := startSessionController(t, workspace, boundary)
	ops := DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	var session plugins.DispatchSessionIntent
	inspect := ops.InspectPlan
	ops.InspectPlan = func(ctx context.Context, i plugins.DispatchSessionIntent) (*plugins.DispatchPlanEvidence, error) {
		session = i
		return inspect(ctx, i)
	}
	phase := map[string]any{"purpose": "configuration", "correlation_key": "configuration-with-helper", "result_job": "configure", "secret_refs": map[string]string{"github_token": "DISPATCH_HELPER_FIXTURE_REFERENCE"}}
	invoke := func(operation, identity, run string) (json.RawMessage, error) {
		phase["operation"] = operation
		phase["identity"] = identity
		phase["run_id"] = run
		raw, _ := json.Marshal(phase)
		if err := os.WriteFile(filepath.Join(workspace, "phase.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return plugins.Dispatch(t.Context(), python, installed, workspace, "enclosing-helper", "task", json.RawMessage(`{"request":"with-helper"}`), os.Stderr, ops)
	}
	raw, err := invoke("inspect", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var plan plugins.DispatchPlanEvidence
	if json.Unmarshal(raw, &plan) != nil || !plan.Bound || plan.SelectionBinding != "actual-configured-runner" {
		t.Fatal("helper plan was not captured", string(raw))
	}
	session.ExpectedIdentity = plan.Identity
	raw, err = invoke("start", plan.Identity, "")
	if err != nil {
		t.Fatal(err)
	}
	var p workflows.DispatchProjection
	if json.Unmarshal(raw, &p) != nil {
		t.Fatal(string(raw))
	}
	awaitDispatcherSessionStatus(t, client, p.RunID, workflows.RunStatusSucceeded)
	raw, err = invoke("result", plan.Identity, p.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var result workflows.DispatchSessionResult
	if json.Unmarshal(raw, &result) != nil || !result.Ready || result.Policy == nil || result.Model != "configured-model" {
		t.Fatal("helper composition lost native evidence", string(raw))
	}
	expectedStructured := json.RawMessage(`{"configured":true,"chosen_model":"MODEL_FORGED"}`)
	if !workflows.JSONValuesEqual(result.Structured, expectedStructured) {
		t.Fatalf("helper structured result changed: got %s, want %s", result.Structured, expectedStructured)
	}
	if strings.Contains(string(raw), "fixture-private-helper-token") || strings.Contains(string(raw), "DISPATCH_HELPER_FIXTURE_REFERENCE") {
		t.Fatal("helper secret/reference escaped result projection", string(raw))
	}
	actions, err := s.Store.ActionAttempts(t.Context(), p.RunID)
	if err != nil || len(actions) != 1 || actions[0].State != "completed" || len(actions[0].Result.Receipt) == 0 || boundary.executions() != 1 {
		t.Fatal("helper did not use durable action journal", actions, err, boundary.executions())
	}
	if _, err = s.Executor.Resume(t.Context(), p.RunID, map[string]string{"github_token": "fixture-private-helper-token"}, false); err != nil || boundary.executions() != 1 {
		t.Fatal("completed helper replayed on recovery", err, boundary.executions())
	}
	stop()
	// Controller restart must restore the same configured boundary before reads
	// or reconciliation; a local bootstrap cannot recreate effect authority.
	s, client, stop = startSessionController(t, workspace, boundary)
	defer stop()
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	raw, err = invoke("start", plan.Identity, "")
	if err != nil {
		t.Fatal(err)
	}
	var retained workflows.DispatchProjection
	if json.Unmarshal(raw, &retained) != nil || retained.RunID != p.RunID || boundary.executions() != 1 {
		t.Fatal("helper restart changed session/effects", string(raw), boundary.executions())
	}
	raw, err = invoke("result", plan.Identity, p.RunID)
	if err != nil {
		t.Fatal(err)
	}
	result = workflows.DispatchSessionResult{}
	if json.Unmarshal(raw, &result) != nil || !result.Ready || result.Policy == nil {
		t.Fatal("helper retained result missing", string(raw))
	}
	if !workflows.JSONValuesEqual(result.Structured, expectedStructured) {
		t.Fatalf("helper structured result changed after restart: got %s, want %s", result.Structured, expectedStructured)
	}
	changed := session
	changed.Intent.SecretRefs = map[string]string{"github_token": "DIFFERENT_HELPER_REFERENCE"}
	if _, err = ops.StartSession(t.Context(), changed); err == nil || boundary.executions() != 1 {
		t.Fatal("changed helper secret binding admitted effects", err, boundary.executions())
	}
}

type dispatcherInspectionProbe struct {
	*clirunner.Runner
	credentialReads int
}

func (p *dispatcherInspectionProbe) SecretValues() map[string]string { p.credentialReads++; return nil }

func TestDispatcherActualRuntimeInspectionDoesNotReadCredentials(t *testing.T) {
	installed := installedSessionPackage(t)
	workspace := sessionWorkspace(t)
	cfg, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
	if err != nil {
		t.Fatal(err)
	}
	runner := &dispatcherInspectionProbe{Runner: &clirunner.Runner{Config: cfg, Workspace: workspace}}
	captured, err := plugins.Capture(installed)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := captured.DispatcherManifest("task")
	if err != nil {
		t.Fatal(err)
	}
	request := json.RawMessage(`{"request":"inspect-only"}`)
	sum := sha256.Sum256(request)
	intent := plugins.DispatchSessionIntent{Intent: plugins.DispatchIntent{Scope: plugins.DispatchScope{Version: 1, RequestID: "inspect-only", RequestDigest: hex.EncodeToString(sum[:]), Skill: "task", Workspace: workspace, OriginalRoot: installed, OriginalDigest: captured.Digest(), HostDigest: manifest.Digest()}, DerivedRoot: installed, DerivedDigest: captured.Digest(), Inputs: map[string]any{"mode": "validation"}}, CorrelationKey: "capability", Purpose: "validation", ResultWorkflow: "workflows/main.yml", ResultJob: "work", ResultStep: "result"}
	server := &Server{Executor: &workflows.Executor{Agents: runner, WorkspaceDir: workspace}}
	raw, _ := json.Marshal(intent)
	response := httptest.NewRecorder()
	server.handle(response, httptest.NewRequest("POST", "/dispatcher/inspect-plan", bytes.NewReader(raw)))
	var evidence plugins.DispatchPlanEvidence
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &evidence) != nil || evidence.SelectionBinding != "actual-configured-runner" || evidence.SelectedRole != "native" || evidence.ExecutionAuthority != "none" || runner.credentialReads != 0 {
		t.Fatal("runtime inspection used credentials or lost actual selection", response.Code, response.Body.String(), runner.credentialReads)
	}
	// Changed workspace config cannot stand in for the running controller role.
	changed := strings.Replace(string(mustReadDispatcherFile(t, filepath.Join(workspace, "agents.yml"))), "configured-model", "changed-model", 1)
	if err = os.WriteFile(filepath.Join(workspace, "agents.yml"), []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	server.handle(response, httptest.NewRequest("POST", "/dispatcher/inspect-plan", bytes.NewReader(raw)))
	if response.Code == 200 || runner.credentialReads != 0 {
		t.Fatal("changed runtime or credential read accepted", response.Code, response.Body.String(), runner.credentialReads)
	}
}
func mustReadDispatcherFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func awaitDispatcherSessionStatus(t *testing.T, client *Client, id, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var run workflows.Run
	for time.Now().Before(deadline) {
		if err := client.Call(t.Context(), "GET", "/runs/"+id, nil, &run); err != nil {
			t.Fatal(err)
		}
		if run.Status == want {
			return
		}
		switch run.Status {
		case workflows.RunStatusFailed, workflows.RunStatusNeedsAttention, workflows.RunStatusCanceled:
			t.Fatalf("session status %s; want %s: %s", run.Status, want, run.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("session status %s; want %s before bounded deadline: %s", run.Status, want, run.Error)
}
