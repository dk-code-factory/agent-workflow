package main

import (
	"context"
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/controller"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPublicWorkerUncertainEffectRetainsObservedInvocation(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "bridge.mjs")
	metadata := filepath.Join(root, "node_modules/@anthropic-ai/claude-agent-sdk")
	if err := os.MkdirAll(metadata, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metadata, "package.json"), []byte(`{"version":"0.3.334"}`), 0600); err != nil {
		t.Fatal(err)
	}
	script := `import readline from 'node:readline';
const emit=x=>process.stdout.write(JSON.stringify({version:2,...x})+'\n');let model,tool;
emit({type:'hello',provider_version:'claude-agent-sdk@0.3.334'});
for await(const line of readline.createInterface({input:process.stdin})){
 const f=JSON.parse(line);
 if(f.type==='turn_start'){model=f.model||'fixture-model';tool=f.broker_tools.find(t=>t.server==='conformance_uncertain');emit({type:'broker_model_identity',data:{requested:f.model||'',resolved:model}});}
 else if(f.type==='model_bound'){
 emit({type:'session',session_id:'fixture'});emit({type:'broker_model_start',session_id:'fixture',data:{response_id:'original-response',model}});
 const proof={response_id:'original-response',model,stop_reason:'tool_use',calls:[{id:'original-effect',name:'mcp__broker__'+tool.wire_name,arguments:{}}],usage:{input_tokens:2,output_tokens:1,cache_read_input_tokens:0,cache_creation_input_tokens:0}};
 emit({type:'broker_batch',session_id:'fixture',data:proof});emit({type:'tool_request',call_id:'original-effect',server:tool.server,tool:tool.name,arguments:{}});emit({type:'blocked',call_ids:['original-effect'],data:proof});
 }else if(f.type==='interrupt'){process.exit(0)}
}`
	if err := os.WriteFile(bridge, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	fixture, count := uncertainMCPFixture()
	defer fixture.Close()
	cfg := clirunner.Config{AgentRuntime: "claude", Agents: map[string]clirunner.Agent{"claude": {Provider: "claude-sdk", Bridge: bridge, Tools: []string{}, MCPGrants: []workflows.ToolGrant{{Server: "conformance_uncertain", Tool: "effect"}}, Authentication: clirunner.Authentication{Mode: "native"}, Limits: clirunner.Limits{MaxWorkers: 4, MaxDepth: 3, MaxTurns: 8}}}, MCPServers: map[string]clirunner.MCPServer{"conformance_uncertain": {Transport: "streamable-http", Endpoint: fixture.URL, Timeout: "10s"}}}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "agents.yml")
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	ref, err := writeManagedWorkflow(root, "claude", "Call effect once", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "fake-no-network-token")
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveFixture(ctx, root, path) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("shutdown timeout")
		}
	}()
	client := controller.NewClient(filepath.Join(root, ".agent-workflow"))
	for client.Call(ctx, "GET", "/health", nil, nil) != nil {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	var run workflows.Run
	if err = client.Call(ctx, "POST", "/runs", controller.StartRequest{Ref: ref}, &run); err != nil {
		t.Fatal(err)
	}
	for {
		if err = client.Call(ctx, "GET", "/runs/"+run.ID, nil, &run); err != nil {
			t.Fatal(err)
		}
		if run.Status != workflows.RunStatusQueued && run.Status != workflows.RunStatusRunning {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if run.Status != workflows.RunStatusNeedsAttention || count.Load() != 1 {
		t.Fatalf("status=%s effects=%d", run.Status, count.Load())
	}
	report := evidence{ProviderVersions: map[string]string{}}
	for _, job := range run.Jobs {
		for _, step := range job.Steps {
			t.Logf("step status=%s outputs=%v", step.Status, step.Outputs)
			p, _ := step.Outputs["provider"].(string)
			v, _ := step.Outputs["provider_version"].(string)
			if p != "" && v != "" {
				report.ProviderVersions[p] = v
			}
		}
	}
	if err = collectObservations(root, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Invocations) != 1 || report.ProviderVersions["claude-sdk"] != "claude-agent-sdk@0.3.334" {
		t.Fatalf("missing observed invocation: %+v", report)
	}
	store, err := workflows.OpenSQLiteInspection(filepath.Join(root, ".agent-workflow"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	usage, err := store.Usage(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	manager := &workflows.WorkerManager{Store: store}
	workers, err := manager.List(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, worker := range workers {
		messages, err := manager.Messages(ctx, run.ID, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range messages {
			t.Logf("durable message id=%s status=%s version=%s", msg.ID, msg.Status, msg.Result.ProviderVersion)
			for _, u := range usage.Invocations {
				if u.ID == msg.ID && u.WorkerID == worker.ID && u.Provider == "claude-sdk" && msg.Result.ProviderVersion == "claude-agent-sdk@0.3.334" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("no exact durable positive provider identity")
	}
	// A journal entry from another run in the same private workspace must not
	// supply coverage or provider versions for this run's physical invocation.
	report.Invocations = append(report.Invocations, observedInvocation{"other-run-message", "codex-app-server", "other-run-version"})
	report.ProviderVersions["codex-app-server"] = "other-run-version"
	if err = collectWorkerObservations(ctx, store, run.ID, usage, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Invocations) != 1 || len(report.ProviderVersions) != 1 || report.ProviderVersions["claude-sdk"] != "claude-agent-sdk@0.3.334" {
		t.Fatalf("duplicate or missing invocation: %+v", report)
	}
	raw, _ = json.Marshal(report)
	t.Logf("observed report=%s", raw)
}

func TestWorkerObservationRequiresOriginalIdentity(t *testing.T) {
	const version = "claude-agent-sdk@0.3.334"
	for _, name := range []string{"failed", "success", "owner-loss-journal", "foreign-run", "foreign-worker", "foreign-message", "missing-version", "unavailable-version", "provider-conflict", "output-version-conflict", "version-conflict", "journal-provider-conflict", "journal-version-conflict", "no-cross-invocation-version"} {
		t.Run(name, func(t *testing.T) {
			invocation := workflows.InvocationUsage{UsageIdentity: workflows.UsageIdentity{ID: "message", RunID: "run", WorkerID: "worker", Kind: "worker", Provider: "claude-sdk"}}
			message := workflows.WorkerMessage{ID: "message", WorkerID: "worker", Status: workflows.RunStatusFailed, Result: workflows.SessionResult{ProviderVersion: version}}
			report := evidence{ProviderVersions: map[string]string{}}
			ok := name == "failed" || name == "success" || name == "owner-loss-journal"
			switch name {
			case "success":
				message.Status = workflows.RunStatusSucceeded
			case "owner-loss-journal":
				message.Result.ProviderVersion = ""
				report.Invocations = []observedInvocation{{"message", "claude-sdk", version}}
			case "foreign-run":
				invocation.RunID = "other-run"
			case "foreign-worker":
				message.WorkerID = "other-worker"
			case "foreign-message":
				message.ID = "other-message"
			case "missing-version":
				message.Result.ProviderVersion = ""
			case "unavailable-version":
				message.Result.ProviderVersion = "unavailable"
			case "provider-conflict":
				message.Result.Outputs = map[string]any{"provider": "codex-app-server"}
			case "output-version-conflict":
				message.Result.Outputs = map[string]any{"provider_version": "other-version"}
			case "version-conflict":
				report.ProviderVersions["claude-sdk"] = "other-version"
			case "journal-provider-conflict":
				report.Invocations = []observedInvocation{{"message", "codex-app-server", version}}
			case "journal-version-conflict":
				report.Invocations = []observedInvocation{{"message", "claude-sdk", "other-version"}}
			case "no-cross-invocation-version":
				message.Result.ProviderVersion = ""
				report.ProviderVersions["claude-sdk"] = version
				report.Invocations = []observedInvocation{{"other-message", "claude-sdk", version}}
			}
			err := observeWorkerInvocation("run", invocation, message, &report)
			if (err == nil) != ok {
				t.Fatalf("accepted=%v want=%v: %v", err == nil, ok, err)
			}
			if ok && (len(report.Invocations) != 1 || report.Invocations[0].ID != "message" || report.ProviderVersions["claude-sdk"] != version) {
				t.Fatalf("wrong identity: %+v", report)
			}
		})
	}
}

func TestProviderIdentityJournalPrecedesTurnCompletion(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "bridge.mjs")
	script := `import readline from 'node:readline';process.stdout.write(JSON.stringify({version:2,type:'hello',provider_version:'claude-agent-sdk@0.3.334'})+'\n');for await(const line of readline.createInterface({input:process.stdin})){if(JSON.parse(line).type==='interrupt')process.exit(0)}`
	if err := os.WriteFile(bridge, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "fake-no-network-token")
	native := &clirunner.Runner{Workspace: root, Config: clirunner.Config{Agents: map[string]clirunner.Agent{"claude": {Provider: "claude-sdk", Bridge: bridge, Authentication: clirunner.Authentication{Mode: "native"}, Tools: []string{"Read"}}}}}
	runner := observingSessionRunner{Runner: native, state: filepath.Join(root, ".agent-workflow")}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	identitySaved := make(chan struct{}, 1)
	go func() {
		_, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "claude", InvocationID: "original-message", Prompt: "not-a-provider-call"}}, func(event workflows.ProviderEvent) {
			if event.Type == "provider_identity" {
				identitySaved <- struct{}{}
			}
		})
		done <- err
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("fake turn failed to stop")
		}
	}()
	select {
	case <-identitySaved:
	case err := <-done:
		done <- err
		t.Fatalf("turn ended before retained observation: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	report := evidence{ProviderVersions: map[string]string{}}
	if err := collectObservations(root, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Invocations) != 1 {
		t.Fatalf("original identity was not saved before its event: %+v", report)
	}
	if got := report.Invocations[0]; got.ID != "original-message" || got.Provider != "claude-sdk" || got.Version != "claude-agent-sdk@0.3.334" {
		t.Fatalf("wrong original invocation: %+v", got)
	}
	if err := saveObservation(runner.state, observedInvocation{"original-message", "claude-sdk", "other-version"}); err == nil {
		t.Fatal("changed original identity accepted")
	}
}
