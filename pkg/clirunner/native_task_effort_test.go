package clirunner

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestNativeHighOriginalCatalogAndAdmission(t *testing.T) {
	role := Agent{Provider: "claude-sdk", Model: workflows.ClaudeNativeHighModel, Tools: []string{"Read", "Bash"}, Bridge: admissionBridgeMetadata(t), Authentication: Authentication{Mode: "native", CredentialEnv: "KEEP_AUTH"}}
	runner := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": role}}}
	before := admissionJSON(t, role)
	high := 0
	for _, name := range []string{"leaf", "audience", "reviewer", "verifier", "fixer"} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join("testdata/native-high-catalog", name+".yaml")
			d, err := workflows.LoadAgentDefinition(p)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(p)
			got, err := admitNativeTaskControls(role, d)
			if err != nil {
				t.Fatal(err)
			}
			actual, err := runner.AdmitNativeTask(d)
			if err != nil || !reflect.DeepEqual(got, actual) {
				t.Fatal(actual, err)
			}
			if got.Bytes != string(raw) || got.DeveloperInstructions != d.DeveloperInstructions || got.NativePolicy != nil {
				t.Fatal("catalog bytes or authority changed")
			}
			if d.ReasoningEffort == "high" {
				high++
				if got.NativeEffortProfile != workflows.ClaudeNativeHighProfile {
					t.Fatal(got)
				}
			} else if got.NativeEffortProfile != "" {
				t.Fatal("empty effort marked")
			}
		})
	}
	if high != 3 || admissionJSON(t, role) != before {
		t.Fatal("catalog/role changed", high)
	}
	for _, variant := range []string{"medium", "wrong-model", "alias", "container", "policy", "profile", "empty-marker", "codex-marker"} {
		t.Run(variant, func(t *testing.T) {
			r := role
			d := &workflows.AgentDefinition{Name: "task", ReasoningEffort: "high"}
			switch variant {
			case "medium":
				d.ReasoningEffort = "medium"
			case "wrong-model":
				d.Model = "other"
			case "alias":
				r.Model = "sonnet"
			case "container":
				r.Execution.Mode = "container"
			case "policy":
				d.ToolPolicy = "read-only"
			case "profile":
				d.NativeEffortProfile = "other"
			case "empty-marker":
				d.ReasoningEffort = ""
				d.NativeEffortProfile = workflows.ClaudeNativeHighProfile
			case "codex-marker":
				r.Provider = "codex-app-server"
				d.NativeEffortProfile = workflows.ClaudeNativeHighProfile
			}
			if _, err := admitNativeTaskControls(r, d); err == nil {
				t.Fatal("unsupported domain admitted")
			}
		})
	}
}

func TestNativeHighProtocolAndReceipt(t *testing.T) {
	for _, variant := range []string{"valid", "no-ready", "no-stop", "duplicate-ready", "duplicate-stop", "medium", "foreign-session", "unrequested", "early-effect", "stop-before-ready", "effect-after-stop"} {
		t.Run(variant, func(t *testing.T) {
			expected := map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": workflows.ClaudeNativeHighModel, "requested": "high"}
			data := map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": workflows.ClaudeNativeHighModel, "requested": "high", "applied": "high"}
			if variant == "medium" {
				data["applied"] = "medium"
			}
			var frames, control bytes.Buffer
			add := func(v map[string]any) {
				v["version"] = 2
				if err := json.NewEncoder(&frames).Encode(v); err != nil {
					t.Fatal(err)
				}
			}
			ready := func() { add(map[string]any{"type": "native_effort_ready", "data": data}) }
			stop := func() { add(map[string]any{"type": "native_effort_stop", "session_id": "original", "data": data}) }
			add(map[string]any{"type": "hello", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion})
			if variant == "early-effect" {
				add(map[string]any{"type": "native_request", "call_id": "effect", "tool": "Read"})
			}
			if variant == "stop-before-ready" {
				stop()
			}
			if variant != "no-ready" {
				ready()
			}
			if variant == "duplicate-ready" {
				ready()
			}
			if variant != "no-stop" {
				stop()
			}
			if variant == "duplicate-stop" {
				stop()
			}
			if variant == "effect-after-stop" {
				add(map[string]any{"type": "native_request", "call_id": "effect", "tool": "Read"})
			}
			session := "original"
			if variant == "foreign-session" {
				session = "other"
			}
			add(map[string]any{"type": "result", "status": "succeeded", "session_id": session, "outputs": map[string]any{"task_effort": "MODEL_FORGED"}})
			input := map[string]any{"native_effort": expected, "model": workflows.ClaudeNativeHighModel}
			if variant == "unrequested" {
				delete(input, "native_effort")
			}
			result, err := bridgeTurn(context.Background(), &frames, &bridgeWriter{writer: &control}, input, nil, nil, func() {})
			if variant != "valid" {
				if err == nil || result.TaskEffort != nil {
					t.Fatal("unverified receipt", result, err)
				}
				return
			}
			if err != nil || result.TaskEffort == nil || !strings.Contains(control.String(), "native_effort_bound") {
				t.Fatal(result, err, control.String())
			}
			d := &workflows.AgentDefinition{Name: "task", Model: workflows.ClaudeNativeHighModel, ReasoningEffort: "high", NativeEffortProfile: workflows.ClaudeNativeHighProfile, Bytes: "retained"}
			req := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{Definition: d, ParentWorkerID: "worker", InvocationID: "message"}}
			if err = nativeEffortReceipt(req, &result); err != nil {
				t.Fatal(err)
			}
			if result.TaskEffort.DefinitionIdentity != workflows.NativeTaskDefinitionIdentity(d) || result.TaskEffort.SessionFingerprint != workflows.NativeTaskSessionFingerprint("original") {
				t.Fatal(result)
			}
			req.Definition = &workflows.AgentDefinition{NativeEffortProfile: workflows.ClaudeNativeHighProfile, Model: "changed"}
			if !errors.Is(nativeEffortReceipt(req, &result), workflows.ErrActionIntegrity) {
				t.Fatal("substituted expected definition accepted")
			}
		})
	}
}

func TestNativeHighScopeAndEmptyPreimage(t *testing.T) {
	base := planReuseRuntimeBase{identity: "base"}
	o := PlanOccurrenceEvidence{Model: workflows.ClaudeNativeHighModel, Effort: "high", Workspace: "/workspace", NativeTools: []string{"Read"}, BrokerGrants: []workflows.ToolGrant{}, Turns: 4, TurnCeiling: 4, OutputDigest: "output"}
	old := planReuseDigest(struct {
		RuntimeBase              string
		InstructionsIdentity     string
		Model, Effort, Workspace string
		NativeTools              []string
		BrokerGrants             []workflows.ToolGrant
		PolicyControls           *workflows.NativeTaskPolicy
		Turns, TurnCeiling       int
		FormattingTool           bool
		OutputDigest             string
	}{base.identity, "instructions", o.Model, o.Effort, o.Workspace, o.NativeTools, o.BrokerGrants, o.NativePolicy, o.Turns, o.TurnCeiling, o.FormattingTool, o.OutputDigest})
	if got := planOccurrenceReuse(base, "instructions", o).RuntimeIdentity; got != old {
		t.Fatal("empty profile changed legacy preimage", got, old)
	}
	o.EffortProfile = workflows.ClaudeNativeHighProfile
	first := planOccurrenceReuse(base, "instructions", o).RuntimeIdentity
	if first == old {
		t.Fatal("new profile reused old scope")
	}
	o.EffortProfile += "changed"
	if planOccurrenceReuse(base, "instructions", o).RuntimeIdentity == first {
		t.Fatal("profile change reused scope")
	}
}

func TestNativeHighWholeCatalogPlanRefusesHiddenControls(t *testing.T) {
	for _, variant := range []string{"leaf-selected", "reviewer-selected", "hidden-medium", "repairs"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			replacePlanSource(&request, "agents.yml", func(s string) string { return strings.ReplaceAll(s, "reader-model", workflows.ClaudeNativeHighModel) })
			selected := "leaf"
			if variant == "reviewer-selected" {
				selected = "reviewer"
			}
			workflow := "jobs: {review: {steps: [{id: inspect, uses: agent/run, with: {agent: {select: " + selected + ", definitions: {leaf: leaf.yaml, audience: audience.yaml, reviewer: reviewer.yaml, verifier: verifier.yaml, fixer: fixer.yaml}}, prompt: Review, output: {format: json, repair-attempts: 0}}}]}}\n"
			if variant == "repairs" {
				workflow = strings.Replace(workflow, "repair-attempts: 0", "repair-attempts: 1", 1)
			}
			replacePlanSource(&request, request.Workflow, func(string) string { return workflow })
			for _, name := range []string{"leaf", "audience", "reviewer", "verifier", "fixer"} {
				raw, err := os.ReadFile(filepath.Join("testdata/native-high-catalog", name+".yaml"))
				if err != nil {
					t.Fatal(err)
				}
				data := string(raw)
				if variant == "hidden-medium" && name == "fixer" {
					data = strings.Replace(data, `reasoning-effort: "high"`, `reasoning-effort: "medium"`, 1)
				}
				if name == "reviewer" {
					replacePlanSource(&request, "workflows/reviewer.yaml", func(string) string { return data })
				} else {
					addPlanSource(&request, "workflows/"+name+".yaml", data)
				}
			}
			report := inspectTestPlan(t, request)
			want := variant == "leaf-selected" || variant == "reviewer-selected"
			if report.Admitted != want {
				t.Fatalf("whole catalog admission=%v want=%v: %+v", report.Admitted, want, report)
			}
			if want && selected == "reviewer" && report.Occurrences[0].EffortProfile != workflows.ClaudeNativeHighProfile {
				t.Fatal("high scoped projection lost profile", report)
			}
			if want && selected == "leaf" && report.Occurrences[0].EffortProfile != "" {
				t.Fatal("empty member acquired profile")
			}
		})
	}
}

func TestNativeHighKnownCostSurvivesMissingStopReceipt(t *testing.T) {
	// Known native terminal accounting remains independent of accepted high
	// completion. Only a fully settled original response reaches this callback.
	var frames, control bytes.Buffer
	add := func(v map[string]any) { v["version"] = 2; _ = json.NewEncoder(&frames).Encode(v) }
	model := workflows.ClaudeNativeHighModel
	expected := map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": model, "requested": "high"}
	data := map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": model, "requested": "high", "applied": "high"}
	usage := map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2, "cache_creation_input_tokens": 5}
	add(map[string]any{"type": "hello", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion})
	add(map[string]any{"type": "native_effort_ready", "data": data})
	add(map[string]any{"type": "broker_model_identity", "data": map[string]any{"requested": model, "resolved": model}})
	add(map[string]any{"type": "broker_model_start", "session_id": "original", "data": map[string]any{"response_id": "response", "model": model}})
	add(map[string]any{"type": "broker_batch", "session_id": "original", "data": map[string]any{"response_id": "response", "model": model, "stop_reason": "end_turn", "usage": usage, "calls": []any{}}})
	add(map[string]any{"type": "result", "session_id": "original", "status": "succeeded", "provider_status": "success", "outputs": map[string]any{"usage": usage, "cost_usd": 0}})
	known := 0
	result, err := bridgeTurnControlled(context.Background(), &frames, &bridgeWriter{writer: &control}, map[string]any{"native_effort": expected, "model": model, "managed_broker": true}, nil, nil, func() {}, nil, nil, nil, func(r workflows.SessionResult) error {
		known++
		if r.TaskEffort != nil {
			t.Fatal("cost callback grants effort authority")
		}
		return nil
	})
	if !errors.Is(err, workflows.ErrActionIntegrity) || known != 1 || result.TaskEffort != nil {
		t.Fatal("missing Stop erased cost or granted success", known, result, err)
	}
}

func TestNativeHighRunTurnBindsReceiptAndRejectsChangedRequest(t *testing.T) {
	const sdk = `export const tool=()=>{};export const createSdkMcpServer=()=>{};
 export function query({prompt,options}){return {
 initializationResult:async()=>({claude_code_version:'2.1.334',hooks_applied:true,hook_on_failure_supported:true,models:[{value:'claude-sonnet-4-6',resolvedModel:'claude-sonnet-4-6',supportsEffort:true,supportedEffortLevels:['high']}]}),
 getSettings:async()=>({applied:{model:'claude-sonnet-4-6',effort:'high'}}),close(){},interrupt:async()=>{},
 async *[Symbol.asyncIterator](){
  if(options.effort!=='high'||JSON.stringify(options.tools)!=='["Read"]')throw Error('changed authority');
  const row=await prompt[Symbol.asyncIterator]().next();if(row.done) return;
  yield{type:'system',subtype:'init',session_id:'original',tools:['Read'],skills:[],plugins:[]};
  await options.hooks.Stop[0].hooks[0]({session_id:'original',effort:{level:'high'},last_assistant_message:'done'});
  yield{type:'result',subtype:'success',session_id:'original',result:'done',usage:{input_tokens:1,output_tokens:1}};
 }}}
 `
	runner := sdkFailureDiagnosticRunner(t, sdk)
	runner.Config.AgentRuntime = "role"
	role := runner.Config.Agents["role"]
	role.Tools = []string{"Read"}
	runner.Config.Agents["role"] = role
	d, err := runner.AdmitNativeTask(&workflows.AgentDefinition{Name: "task", ReasoningEffort: "high", Bytes: "source"})
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{"valid", "stripped", "model", "repair", "repairs", "skill"} {
		t.Run(variant, func(t *testing.T) {
			copy := *d
			req := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "role", Definition: &copy, ParentWorkerID: "worker", InvocationID: "message", Prompt: "original"}}
			switch variant {
			case "stripped":
				copy.NativeEffortProfile = ""
			case "model":
				req.Model = "other"
			case "repair":
				req.RepairOnly = true
			case "repairs":
				req.Output = &workflows.AgentOutputContract{RepairAttempts: 1}
			case "skill":
				req.Skill = &workflows.SkillInvocation{}
			}
			result, err := runner.RunTurn(t.Context(), req, nil)
			if variant != "valid" {
				if err == nil {
					t.Fatal("changed request dispatched", result)
				}
				return
			}
			if err != nil || result.TaskEffort == nil || result.TaskEffort.Agent != "worker" || result.TaskEffort.InvocationID != "message" || result.TaskEffort.DefinitionIdentity != workflows.NativeTaskDefinitionIdentity(d) {
				t.Fatal(result, err)
			}
		})
	}
}

// Only the SDK stream is substituted. The maintained bridge, public Runner,
// original native agent/run dispatch, worker persistence and cost ledger run.
type nativeHighMockPreflight struct{ *Runner }

func (nativeHighMockPreflight) Preflight(context.Context, []string) error { return nil }

func TestNativeHighMaintainedBridgeFailureDurability(t *testing.T) {
	for _, variant := range []string{"control", "second-spawn", "provider", "api-rate_limit", "api-overloaded", "api-server_error", "auth-terminal", "auth-exception", "auth-status", "api-authentication_failed", "api-oauth_org_not_allowed", "api-cloud_credential_error", "missing-stop", "unproved-terminal"} {
		t.Run(variant, func(t *testing.T) {
			sdk := `import {writeFileSync} from 'node:fs';
export const tool=()=>{};export const createSdkMcpServer=()=>{};
export function query({prompt,options}) {
 if(VARIANT==='second-spawn'){const owned=options.spawnClaudeCodeProcess({command:process.execPath,args:['-e','setInterval(()=>{},1000)'],env:{PATH:process.env.PATH}});owned.once('exit',(code,signal)=>writeFileSync('second-spawn-original-exit',JSON.stringify({code,signal})));}
 return {
 initializationResult:async()=>({claude_code_version:'2.1.334',hooks_applied:true,hook_on_failure_supported:true,models:[{value:'claude-sonnet-4-6',resolvedModel:'claude-sonnet-4-6',supportsEffort:true,supportedEffortLevels:['high']}]}),
 getSettings:async()=>({applied:{model:'claude-sonnet-4-6',effort:EFFORT}}),close(){},interrupt:async()=>{},
 async *[Symbol.asyncIterator](){
  const row=await prompt[Symbol.asyncIterator]().next();if(row.done)return;
  const session_id='original';
  yield {type:'system',subtype:'init',session_id,tools:options.tools,skills:[],plugins:[]};
  if(VARIANT==='missing-stop') {
   yield {type:'stream_event',session_id,event:{type:'message_start',message:{id:'original-response',model:'claude-sonnet-4-6',usage:{input_tokens:11,cache_read_input_tokens:2,cache_creation_input_tokens:5,output_tokens:0}}}};
   yield {type:'stream_event',session_id,event:{type:'message_delta',delta:{stop_reason:'end_turn'},usage:{output_tokens:3}}};
   yield {type:'stream_event',session_id,event:{type:'message_stop'}};
  }
  if(VARIANT==='second-spawn'){const replacement=options.spawnClaudeCodeProcess({command:process.execPath,args:['-e',` + "`require('node:fs').writeFileSync('second-spawn-effect','unsafe');setInterval(()=>{},1000)`" + `],env:{PATH:process.env.PATH}});writeFileSync('second-spawn-returned',String(replacement.pid));}
  if(VARIANT.startsWith('api-')) {yield {type:'assistant',session_id,error:VARIANT.slice(4),message:{content:[{type:'text',text:'RAW_SECRET'}]}};return;}
  if(VARIANT==='auth-exception') throw Error('403 forbidden RAW_SECRET');
  if(VARIANT==='auth-status') throw Object.assign(Error('RAW_SECRET'),{status:401});
  if(VARIANT==='provider'||VARIANT==='auth-terminal') await options.hooks.Stop[0].hooks[0]({session_id,effort:{level:'high'}});
  yield {type:'result',session_id,subtype:VARIANT==='provider'||VARIANT==='auth-terminal'?'error_during_execution':'success',result:'original',usage:{input_tokens:11,cache_read_input_tokens:2,cache_creation_input_tokens:5,output_tokens:3},total_cost_usd:0.0123,errors:[VARIANT==='auth-terminal'?'authentication failed RAW_SECRET':'RAW_SECRET']};
 }}}
`
			sdk = strings.ReplaceAll(sdk, "EFFORT", `"high"`)
			if variant == "control" {
				sdk = strings.Replace(sdk, `effort:"high"`, `effort:"medium"`, 1)
			}
			sdk = strings.ReplaceAll(sdk, "VARIANT", `"`+variant+`"`)
			runner := sdkFailureDiagnosticRunner(t, sdk)
			runner.Config.AgentRuntime = "role"
			role := runner.Config.Agents["role"]
			managed := variant == "missing-stop" || variant == "unproved-terminal"
			if !managed {
				role.Tools = []string{"Read"}
			}
			runner.Config.Agents["role"] = role
			root := runner.Workspace
			if err := os.Mkdir(filepath.Join(root, "workflows"), 0700); err != nil {
				t.Fatal(err)
			}
			for name, data := range map[string]string{
				"main.yml":      "jobs: {review: {steps: [{id: original, uses: agent/run, with: {agent: reviewer.yaml, prompt: Original, turns: 2}}]}}\n",
				"reviewer.yaml": "name: reviewer\ndescription: Review.\ninstructions: Review the original.\nreasoning-effort: high\n",
			} {
				if err := os.WriteFile(filepath.Join(root, "workflows", name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			slots := make(chan struct{}, 1)
			workers := &workflows.WorkerManager{Store: store, Slots: slots, Factory: func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
				return runner, role.Tools, nil, nil
			}}
			if err = workers.Init(ctx); err != nil {
				t.Fatal(err)
			}
			serveCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); workers.Serve(serveCtx) }()
			defer func() {
				stop()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Error("mock workers did not join")
				}
			}()
			executor := &workflows.Executor{WorkspaceDir: root, Agents: nativeHighMockPreflight{runner}, Store: store, Workers: workers, Slots: slots, BeforeFinalize: workers.StopRun}
			run, runErr := executor.Run(ctx, workflows.RunRequest{Ref: "workflows/main.yml"})
			if runErr == nil || run == nil || run.Status != workflows.RunStatusFailed && run.Status != workflows.RunStatusNeedsAttention {
				t.Fatal(run, runErr)
			}
			// Read the actual native dispatch's private durable mailbox, not a forged
			// SessionResult or a hand-written Go terminal frame.
			db, err := sql.Open("sqlite", filepath.Join(root, "state", "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var raw []byte
			if err = db.QueryRowContext(ctx, "SELECT record FROM messages LIMIT 1").Scan(&raw); err != nil {
				t.Fatal(runErr, err)
			}
			var message workflows.WorkerMessage
			if err = json.Unmarshal(raw, &message); err != nil {
				t.Fatal(err)
			}
			if message.Status != workflows.RunStatusFailed || message.Result.TaskEffort != nil || strings.Contains(message.Error, "RAW_SECRET") {
				t.Fatal(message)
			}
			expectedUnsafe := "action_integrity"
			if managed {
				expectedUnsafe = "integrity"
			}
			ordinary := variant == "provider" || variant == "api-rate_limit" || variant == "api-overloaded" || variant == "api-server_error"
			auth := strings.HasPrefix(variant, "auth-") || strings.HasPrefix(variant, "api-authentication") || strings.HasPrefix(variant, "api-oauth") || strings.HasPrefix(variant, "api-cloud")
			if auth {
				expectedUnsafe = "authentication"
			}
			if ordinary {
				expectedUnsafe = ""
			}
			if message.UnsafeFailureClass != expectedUnsafe {
				t.Fatal("control classification lost", message, runErr)
			}
			if variant == "second-spawn" {
				for _, name := range []string{"second-spawn-effect", "second-spawn-returned"} {
					if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
						t.Fatal("replacement spawned/effected", name, err)
					}
				}
				raw, err := os.ReadFile(filepath.Join(root, "second-spawn-original-exit"))
				if err != nil || !strings.Contains(string(raw), "SIGKILL") {
					t.Fatal("original was not killed and joined", string(raw), err)
				}
			}
			if ordinary && message.FailureAcknowledgement == nil {
				t.Fatal("ordinary provider original lost acknowledgement policy", message)
			}
			if !ordinary {
				request := workflows.WorkerFailureRequest{RunID: run.ID, WorkerID: message.WorkerID, MessageID: message.ID, Generation: run.Generation, Owner: run.Owner, RequestID: "forbidden-ack", Reason: "must remain unsafe", Evidence: "original"}
				if _, err = workers.AcknowledgeFailure(ctx, request); err == nil {
					t.Fatal("control failure acknowledged")
				}
				if message.FailureAcknowledgement != nil {
					t.Fatal("native agent/run autoacknowledged integrity failure")
				}
			}
			var calls int
			if err = db.QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&calls); err != nil || calls != 1 {
				t.Fatal("original task reopened", calls, err)
			}
			report, err := store.Usage(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if variant == "missing-stop" {
				if report.Summary.KnownCostUSD == nil || *report.Summary.KnownCostUSD != 0.0123 || report.Summary.Complete {
					t.Fatal("known original cost lost/settled", report)
				}
				var state string
				var finished bool
				if err = db.QueryRowContext(ctx, "SELECT json_extract(CAST(record AS TEXT),'$.managed_sdk_attempt.state') FROM usage_observations WHERE observation_key='managed-sdk-attempt'").Scan(&state); err != nil {
					t.Fatal(err)
				}
				if err = db.QueryRowContext(ctx, "SELECT json_extract(CAST(record AS TEXT),'$.finished') FROM usage_invocations LIMIT 1").Scan(&finished); err != nil {
					t.Fatal(err)
				}
				if state != "active" || finished {
					t.Fatal("rejected control completion settled original", state, finished)
				}
				var checkpoints, baselines int
				if err = db.QueryRowContext(ctx, "SELECT count(*) FROM usage_session_counters").Scan(&baselines); err != nil {
					t.Fatal(err)
				}
				if err = db.QueryRowContext(ctx, "SELECT count(*) FROM usage_observations WHERE observation_key='managed-sdk-attempt' AND json_type(CAST(record AS TEXT),'$.managed_sdk_attempt.terminal')='object'").Scan(&checkpoints); err != nil {
					t.Fatal(err)
				}
				if checkpoints != 0 || baselines != 0 {
					t.Fatal("known cost granted completion authority", checkpoints, baselines)
				}
			} else if managed && report.Summary.KnownCostUSD != nil && *report.Summary.KnownCostUSD != 0 {
				t.Fatal("unproved terminal granted cost", report)
			}
			if !ordinary {
				if _, err = executor.Resume(ctx, run.ID, nil, true); err == nil {
					t.Fatal("explicit retry accepted unsafe original")
				}
				if err = db.QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&calls); err != nil || calls != 1 {
					t.Fatal("explicit retry reopened original", calls, err)
				}
				var retained []byte
				if err = db.QueryRowContext(ctx, "SELECT record FROM messages WHERE id=?", message.ID).Scan(&retained); err != nil || !bytes.Equal(raw, retained) {
					t.Fatal("unsafe original evidence changed during retry", err, string(retained))
				}
			}
		})
	}
}

func TestNativeHighTerminalObservationRejectsUnboundAccounting(t *testing.T) {
	for _, variant := range []string{"valid", "early", "unrequested", "duplicate", "session", "empty-session", "model", "expected-model", "provider-status", "extra", "usage-extra", "usage-missing", "fraction", "overflow", "cost-negative", "cost-string", "cost-null", "proof-missing", "proof-mismatch"} {
		t.Run(variant, func(t *testing.T) {
			expected := map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": workflows.ClaudeNativeHighModel, "requested": "high"}
			observation := map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": workflows.ClaudeNativeHighModel, "requested": "high", "applied": "high"}
			usage := map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2, "cache_creation_input_tokens": 5}
			data := map[string]any{"model": workflows.ClaudeNativeHighModel, "provider_status": "success", "usage": usage, "cost_usd": 0.0123}
			frame := map[string]any{"type": "native_effort_terminal", "session_id": "original", "data": data}
			input := map[string]any{"native_effort": expected, "session_id": "original", "model": workflows.ClaudeNativeHighModel, "managed_broker": true}
			switch variant {
			case "unrequested":
				delete(input, "native_effort")
			case "session":
				frame["session_id"] = "replacement"
			case "empty-session":
				delete(frame, "session_id")
			case "model":
				data["model"] = "other"
			case "expected-model":
				input["model"] = "other"
			case "provider-status":
				data["provider_status"] = "failed"
			case "extra":
				data["raw"] = "untrusted"
			case "usage-extra":
				usage["raw"] = 1
			case "usage-missing":
				delete(data, "usage")
			case "fraction":
				usage["input_tokens"] = 1.5
			case "overflow":
				usage["input_tokens"] = 9007199254740992.0
			case "cost-negative":
				data["cost_usd"] = -1
			case "cost-string":
				data["cost_usd"] = "0.0123"
			case "cost-null":
				data["cost_usd"] = nil
			}
			var frames, control bytes.Buffer
			add := func(v map[string]any) {
				v["version"] = 2
				if err := json.NewEncoder(&frames).Encode(v); err != nil {
					t.Fatal(err)
				}
			}
			add(map[string]any{"type": "hello", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion})
			if variant == "early" {
				add(frame)
			}
			add(map[string]any{"type": "native_effort_ready", "data": observation})
			if variant != "proof-missing" {
				proofUsage := map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2, "cache_creation_input_tokens": 5}
				if variant == "proof-mismatch" {
					proofUsage["input_tokens"] = 12
				}
				add(map[string]any{"type": "broker_model_start", "session_id": "original", "data": map[string]any{"response_id": "original-response", "model": workflows.ClaudeNativeHighModel}})
				add(map[string]any{"type": "broker_batch", "session_id": "original", "data": map[string]any{"response_id": "original-response", "model": workflows.ClaudeNativeHighModel, "stop_reason": "end_turn", "usage": proofUsage, "calls": []any{}}})
			}
			add(frame)
			if variant == "duplicate" {
				add(frame)
			}
			add(map[string]any{"type": "result", "session_id": "original", "status": "failed", "error_class": "action_integrity", "error": "fixed control failure"})
			known := 0
			result, err := bridgeTurnControlled(t.Context(), &frames, &bridgeWriter{writer: &control}, input, nil, nil, func() {}, nil, nil, nil, func(r workflows.SessionResult) error {
				known++
				if r.TaskEffort != nil || r.Outputs["cost_usd"] != 0.0123 || r.SessionID != "original" {
					t.Fatal("accounting grants control or loses original", r)
				}
				return nil
			})
			want := 0
			if variant == "valid" || variant == "duplicate" {
				want = 1
			}
			if !errors.Is(err, workflows.ErrActionIntegrity) || known != want || result.TaskEffort != nil {
				t.Fatal("unbound accounting accepted", known, want, result, err)
			}
		})
	}
}

func TestNativeHighRequestedSessionRejectsFirstReplacementBeforeEffects(t *testing.T) {
	var frames, control bytes.Buffer
	for _, frame := range []map[string]any{
		{"type": "hello", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion},
		{"type": "native_effort_ready", "data": map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": workflows.ClaudeNativeHighModel, "requested": "high", "applied": "high"}},
		{"type": "session", "session_id": "replacement"},
		{"type": "native_request", "session_id": "replacement", "tool": "Read", "call_id": "unsafe"},
	} {
		frame["version"] = 2
		_ = json.NewEncoder(&frames).Encode(frame)
	}
	result, err := bridgeTurn(t.Context(), &frames, &bridgeWriter{writer: &control}, map[string]any{"session_id": "original", "model": workflows.ClaudeNativeHighModel, "native_effort": map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": workflows.ClaudeNativeHighModel, "requested": "high"}}, nil, nil, func() {})
	if !errors.Is(err, workflows.ErrActionIntegrity) || result.TaskEffort != nil || strings.Contains(control.String(), "native_permit") {
		t.Fatal("first replacement reached native authority", result, err, control.String())
	}
}

func TestNativeHighFailureClassWhitelist(t *testing.T) {
	for _, variant := range []string{"authentication", "action_integrity", "unknown", "unrequested", "succeeded"} {
		t.Run(variant, func(t *testing.T) {
			class := "authentication"
			if variant == "unknown" {
				class = "model-forged"
			}
			if variant == "action_integrity" {
				class = variant
			}
			status := "failed"
			if variant == "succeeded" {
				status = "succeeded"
			}
			var frames, control bytes.Buffer
			for _, f := range []map[string]any{{"type": "hello", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion}, {"type": "result", "status": status, "error_class": class}} {
				f["version"] = 2
				_ = json.NewEncoder(&frames).Encode(f)
			}
			input := map[string]any{"model": workflows.ClaudeNativeHighModel, "native_effort": map[string]any{"profile": workflows.ClaudeNativeHighProfile, "model": workflows.ClaudeNativeHighModel, "requested": "high"}}
			if variant == "unrequested" {
				delete(input, "native_effort")
			}
			_, err := bridgeTurn(t.Context(), &frames, &bridgeWriter{writer: &control}, input, nil, nil, func() {})
			if err == nil || variant == "authentication" && (errors.Is(err, workflows.ErrActionIntegrity) || workflows.FailureClass(err) != "authentication") || variant != "authentication" && !errors.Is(err, workflows.ErrActionIntegrity) {
				t.Fatal("invalid failure classification", variant, err)
			}
		})
	}
}
