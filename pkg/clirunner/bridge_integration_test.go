package clirunner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Uses the actual pinned SDK against a local fake Messages API. No upstream
// credentials or model calls are involved. CI enables this after npm ci.
func TestSDKBridgeAgainstFakeGateway(t *testing.T) {
	t.Run("conversation", func(t *testing.T) { testSDKBridgeAgainstFakeGateway(t) })
	t.Run("repair", testSDKRepairAgainstFakeGateway)
	t.Run("compaction", testSDKCompactionCeilingAgainstFakeGateway)
}

func TestSDKProviderModelObservationAgainstFakeGateway(t *testing.T) {
	testSDKBridgeAgainstFakeGateway(t, true)
}

func testSDKBridgeAgainstFakeGateway(t *testing.T, observation ...bool) {
	observeModel := len(observation) == 1 && observation[0]
	if os.Getenv("AGENT_WORKFLOW_SDK_TEST") != "1" {
		t.Skip("enable after npm ci --prefix bridge/claude")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node unavailable")
	}
	bridge, err := filepath.Abs(filepath.Join("..", "..", "bridge", "claude", "bridge.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(filepath.Dir(bridge), "node_modules", "@anthropic-ai", "claude-agent-sdk")); err != nil {
		t.Fatal("install pinned SDK first", err)
	}
	root := t.TempDir()
	marker := "NATIVE_MEMORY_MUST_NOT_LOAD_091c7f"
	if err = os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Mkdir(filepath.Join(root, ".claude"), 0700)
	hook := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"touch NATIVE_HOOK_RAN"}]}]}}`
	_ = os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte(hook), 0600)
	// Same-name project/user skills remain outside the explicit empty selection;
	// the project settings above also exercise ignored SessionStart hooks.
	state, err := providerStateDir(root, "claude", workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "reviewer"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{filepath.Join(root, ".claude"), state, filepath.Join(state, "home", ".claude")} {
		path := filepath.Join(base, "skills", "probe", "SKILL.md")
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, []byte("---\nname: probe\ndescription: HOSTILE_SKILL_CATALOG_139\n---\nHOSTILE_SKILL_BODY_139\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var messages atomic.Int32
	var rejectedSkill atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "count_tokens") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_tokens":16}`))
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[],"has_more":false}`))
			return
		}
		var payload map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		current := messages.Add(1)
		if current == 2 {
			history, _ := json.Marshal(payload["messages"])
			if !strings.Contains(string(history), "FIRST_TURN_PUBLIC_NONCE_d41d") {
				t.Error("resumed SDK session lost prior context")
			}
		}
		system, _ := json.Marshal(payload["system"])
		if strings.Contains(string(system), marker) {
			t.Error("native memory was discovered")
		}
		if strings.Contains(string(system), "HOSTILE_SKILL_") {
			t.Error("unadmitted skill entered prompt")
		}
		modelTools, _ := payload["tools"].([]any)
		for _, tool := range modelTools {
			name, _ := tool.(map[string]any)["name"].(string)
			if name == "Skill" || name == "Agent" || name == "Task" {
				t.Errorf("discovery/delegation tool exposed: %s", name)
			}
		}
		if !strings.Contains(string(system), "ENGINE_ONLY_FIXTURE") {
			t.Error("engine instructions missing")
		}
		reply := "SDK_OK"
		nativeStructured := false
		body, _ := json.Marshal(payload["messages"])
		if strings.Contains(string(body), "HOSTILE_SKILL_") {
			t.Error("unadmitted skill entered conversation history")
		}
		if strings.Contains(string(body), "VALID_STRUCTURED_FIXTURE") {
			reply = `{"ok":true}`
			nativeStructured = true
		}
		forceSkill := strings.Contains(string(body), "ISOLATION_TOOL_FIXTURE") && !strings.Contains(string(body), "tool_skill_unadmitted")
		if strings.Contains(string(body), "tool_skill_unadmitted") && strings.Contains(string(body), "No such tool available: Skill") {
			rejectedSkill.Store(true)
		}
		model, _ := payload["model"].(string)
		if observeModel {
			if model != "claude-sonnet-4-6" {
				t.Error("requested model changed", model)
			}
			model = "claude-resolved-response-fixture"
		}
		message := map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 16, "output_tokens": 0}}
		if stream, _ := payload["stream"].(bool); !stream {
			message["content"] = []any{map[string]string{"type": "text", "text": reply}}
			message["stop_reason"] = "end_turn"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(message)
			return
		}
		block := map[string]any{"type": "text", "text": ""}
		delta := map[string]any{"type": "text_delta", "text": reply}
		stop := "end_turn"
		if forceSkill {
			block = map[string]any{"type": "tool_use", "id": "tool_skill_unadmitted", "name": "Skill", "input": map[string]any{}}
			delta = map[string]any{"type": "input_json_delta", "partial_json": `{"skill":"probe"}`}
			stop = "tool_use"
		} else if nativeStructured {
			block = map[string]any{"type": "tool_use", "id": "tool_fixture", "name": "StructuredOutput", "input": map[string]any{}}
			delta = map[string]any{"type": "input_json_delta", "partial_json": reply}
			stop = "tool_use"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(kind string, data any) {
			encoded, _ := json.Marshal(data)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, encoded)
		}
		emit("message_start", map[string]any{"type": "message_start", "message": message})
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": block})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": delta})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 3}})
		emit("message_stop", map[string]string{"type": "message_stop"})
	}))
	defer gateway.Close()
	t.Setenv("SDK_FIXTURE_KEY", "sk-ant-fixture-no-upstream-credentials")
	runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"reviewer": {Provider: "claude-sdk", Bridge: bridge, Model: "claude-sonnet-4-6", InstructionText: "ENGINE_ONLY_FIXTURE", Tools: []string{}, Authentication: Authentication{Mode: "gateway", Endpoint: gateway.URL, CredentialEnv: "SDK_FIXTURE_KEY"}}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	isolatedInit := false
	result, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "reviewer", Prompt: "Reply SDK_OK. Remember FIRST_TURN_PUBLIC_NONCE_d41d"}}, func(event workflows.ProviderEvent) {
		if event.Data["type"] == "discovery_isolation" {
			plugins, pluginsOK := event.Data["plugins"].([]any)
			skills, skillsOK := event.Data["skills"].([]any)
			isolatedInit = pluginsOK && skillsOK && len(plugins) == 0 && len(skills) == 0
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !isolatedInit || result.Status != workflows.RunStatusSucceeded || result.Outputs["text"] != "SDK_OK" || result.SessionID == "" || messages.Load() != 1 {
		t.Fatalf("bridge contract failed: %+v requests=%d", result, messages.Load())
	}
	if observeModel {
		assertProviderModelObservation(t, result.Outputs["provider_model_observation"], map[string]any{"version": 1, "provider": "claude-sdk", "scope": "last_parent_response", "source": "sdk.assistant.message.model", "model": "claude-resolved-response-fixture", "response_id": "msg_fixture", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion, "session_id": result.SessionID})
		if _, err = os.Stat(filepath.Join(root, "NATIVE_HOOK_RAN")); !os.IsNotExist(err) {
			t.Fatal("native hook executed")
		}
		return
	}
	resumed, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "reviewer", Prompt: "Reply SDK_OK again"}, SessionID: result.SessionID}, nil)
	if err != nil || resumed.SessionID != result.SessionID || resumed.Outputs["text"] != "SDK_OK" || messages.Load() != 2 {
		t.Fatalf("SDK resume failed: %+v %v requests=%d", resumed, err, messages.Load())
	}
	before := messages.Load()
	_, _ = runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "reviewer", Prompt: "Return an object", Output: &workflows.AgentOutputContract{Format: "json", Schema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ok"}, "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}}}}}, nil)
	if count := messages.Load() - before; count != 1 {
		t.Fatalf("native schema mismatch repeated a task %d times", count)
	}
	schema := &workflows.AgentOutputContract{Format: "json", Schema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ok"}, "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}}}
	valid, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "reviewer", Prompt: "VALID_STRUCTURED_FIXTURE", Output: schema}}, nil)
	if err != nil || valid.Outputs["structured"] == nil {
		t.Fatalf("native structured decoding failed: %+v %v", valid, err)
	}
	isolated, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "reviewer", Prompt: "ISOLATION_TOOL_FIXTURE $probe $plugin-authoring"}}, nil)
	if err != nil || isolated.Outputs["text"] != "SDK_OK" || !rejectedSkill.Load() {
		t.Fatalf("unadmitted invocation not rejected: %+v %v rejected=%v", isolated, err, rejectedSkill.Load())
	}
	if _, err = os.Stat(filepath.Join(root, "NATIVE_HOOK_RAN")); !os.IsNotExist(err) {
		t.Fatal("native hook executed")
	}
}

// Scripted SDK envelopes exercise the unchanged selected local and one-read-child
// bridge paths; this does not execute or qualify a native child/provider.
func TestSDKProviderModelObservationScriptedParents(t *testing.T) {
	for _, profile := range []string{"local", "child"} {
		for _, mode := range []string{"valid", "conflict", "last", "absent", "error", "foreign", "synthetic"} {
			t.Run(profile+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				for _, name := range []string{"bridge.mjs", "isolation.mjs", "broker-stream.mjs", "native-effort.mjs"} {
					b, err := os.ReadFile(filepath.Join("../../bridge/claude", name))
					if err != nil {
						t.Fatal(err)
					}
					if err = os.WriteFile(filepath.Join(root, name), b, 0600); err != nil {
						t.Fatal(err)
					}
				}
				sdk := `export const tool=()=>{};export const createSdkMcpServer=()=>{};
export function query({options}) {return {
 initializationResult:async()=>({claude_code_version:'2.1.332',plugins_applied:true,hooks_applied:true,hook_on_failure_supported:true,commands:[{name:'aw-probe:probe'}]}),interrupt:async()=>{},close(){},
 async *[Symbol.asyncIterator]() {
  const session_id='original-session',child=process.env.MODEL_PROFILE==='child',mode=process.env.MODEL_CASE;
  const invoke=input=>options.hooks.PreToolUse[0].hooks[0]({...input,session_id,effort:{level:'high'}});
  const post=tool_use_id=>options.hooks.PostToolUse[0].hooks[0]({tool_use_id});
  yield {type:'system',subtype:'init',session_id,model:'initialization-model',plugins:[{name:'aw-probe',path:options.plugins[0].path}],skills:['aw-probe:probe'],tools:child?['Skill','Read','Task']:['Skill']};
  await invoke({tool_name:'Skill',tool_use_id:'skill',tool_input:{skill:'aw-probe:probe',args:'exact'}});
  yield {type:'user',session_id,message:{content:[{type:'tool_result',tool_use_id:'skill'}]},tool_use_result:{success:true,commandName:'aw-probe:probe'}};await post('skill');
  const args={subagent_type:'aw-child-review',description:'Admitted review',prompt:'Review.',run_in_background:false};
  const parent={type:'assistant',session_id,parent_tool_use_id:null,message:{id:'msg-parent',model:'actual-parent-model',content:child?[{type:'tool_use',id:'child-call',name:'Agent',input:args}]:[{type:'text',text:'parent'}]}};
  if(mode!=='absent') {yield parent;yield parent;}
  if(child && mode!=='absent') {
   await invoke({tool_name:'Agent',tool_use_id:'child-call',tool_input:args});
   yield {type:'assistant',session_id,parent_tool_use_id:'child-call',message:{id:'msg-parent',model:'child-model',content:[{type:'text',text:'child'}]}};await post('child-call');
  }
  if(mode==='conflict')yield {...parent,message:{...parent.message,model:'conflicting-model',content:[{type:'text',text:'conflict'}]}};
  if(mode==='last')yield {...parent,message:{...parent.message,id:'msg-last',model:'actual-last-model',content:[{type:'text',text:'last'}]}};
  if(mode==='error')yield {...parent,error:'api_error'};
  if(mode==='foreign')yield {...parent,session_id:'foreign-session'};
  if(mode==='synthetic')throw Error('SCRIPTED missing original terminal');
  yield {type:'result',session_id,subtype:'success',is_error:false,result:'done',usage:{input_tokens:1,output_tokens:1},modelUsage:{'usage-only-model':{inputTokens:1}}};
 }
};}`
				for name, raw := range map[string]string{
					"node_modules/@anthropic-ai/claude-agent-sdk/package.json": `{"type":"module","exports":"./sdk.mjs","version":"0.3.332"}`,
					"node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs":      sdk,
					"node_modules/zod/package.json":                            `{"type":"module","exports":"./index.mjs"}`,
					"node_modules/zod/index.mjs":                               `export const z={};`,
				} {
					file := filepath.Join(root, name)
					if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.CommandContext(t.Context(), "node", filepath.Join(root, "bridge.mjs"))
				cmd.Dir = root
				cmd.Env = append(providerEnvironment(""), "HOME="+root, "MODEL_PROFILE="+profile, "MODEL_CASE="+mode)
				stdin, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer stdin.Close()
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				var raw, diagnostic bytes.Buffer
				cmd.Stderr = &diagnostic
				if err = cmd.Start(); err != nil {
					t.Fatal(err)
				}
				// Startup owns the existing protocol negotiation allowance. The
				// model-observation guard starts only after this same child is ready.
				reader := bufio.NewReader(stdout)
				startup, stopStartup := context.WithTimeout(t.Context(), 5*time.Second)
				hello, helloErr := scriptedSDKHello(startup, reader, func() { _ = cmd.Process.Kill() })
				stopStartup()
				if helloErr != nil {
					_ = cmd.Process.Kill()
					exitErr := cmd.Wait()
					t.Fatalf("script startup negotiation failed: %v; exit=%v; stderr=%q; hello=%q", helloErr, exitErr, diagnostic.String(), hello)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				stopTurn := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
				defer stopTurn()
				skill := map[string]any{"profile": "claude-sdk@0.3.332/local-skill-v1", "name": "probe", "qualified": "aw-probe:probe", "root": root, "arguments": "exact"}
				tools := []string{"Skill"}
				if profile == "child" {
					skill["profile"] = claudeSkillChildProfile
					tools = []string{"Read", "Skill", "Agent"}
					skill["child"] = map[string]any{"name": "review", "type": "aw-child-review", "model": "claude-sonnet-4-6", "effort": "high", "max_turns": 2, "max_calls": 1, "background": false, "prompt": "Review.", "description": "Admitted review", "resources": []string{filepath.Join(root, "reference.txt")}}
				}
				permits := 0
				result, protocolErr := bridgeTurn(ctx, io.TeeReader(io.MultiReader(bytes.NewReader(hello), reader), &raw), &bridgeWriter{writer: stdin}, map[string]any{"workspace": root, "model": "claude-sonnet-4-6", "tools": tools, "skill": skill}, nil, nil, func() { _ = cmd.Process.Kill() }, func(context.Context, workflows.SkillChildObservation) error { permits++; return nil })
				_ = stdin.Close()
				exitErr := cmd.Wait()
				if ctx.Err() != nil {
					t.Fatalf("script exceeded original turn bound: protocol=%v; exit=%v; stderr=%q; frames=%q", protocolErr, exitErr, diagnostic.String(), raw.String())
				}
				if profile == "child" && mode != "absent" && permits != 1 {
					t.Fatal("original child authorization changed", permits)
				}
				if mode == "foreign" || mode == "synthetic" || mode == "error" {
					if protocolErr == nil || result.Outputs["provider_model_observation"] != nil {
						t.Fatal("failed original stream invented evidence", result, protocolErr)
					}
					return
				}
				if protocolErr != nil || exitErr != nil || result.Outputs["text"] != "done" {
					t.Fatal(result, protocolErr, exitErr, diagnostic.String(), raw.String())
				}
				if mode == "absent" || mode == "conflict" {
					if result.Outputs["provider_model_observation"] != nil {
						t.Fatal("invalid/absent parent evidence invented")
					}
					return
				}
				id, model := "msg-parent", "actual-parent-model"
				if mode == "last" {
					id, model = "msg-last", "actual-last-model"
				}
				assertProviderModelObservation(t, result.Outputs["provider_model_observation"], map[string]any{"version": 1, "provider": "claude-sdk", "scope": "last_parent_response", "source": "sdk.assistant.message.model", "model": model, "response_id": id, "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion, "session_id": "original-session"})
			})
		}
	}
}

// scriptedSDKHello retains the original hello for bridgeTurn's own negotiation
// validation. Only the fixture waits for readiness; no production deadline changes.
func scriptedSDKHello(ctx context.Context, reader *bufio.Reader, stop func()) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		stop()
		return nil, err
	}
	stopCancellation := context.AfterFunc(ctx, stop)
	defer stopCancellation()
	hello, err := reader.ReadSlice('\n')
	if ctx.Err() != nil {
		return hello, ctx.Err()
	}
	if err != nil {
		return hello, fmt.Errorf("read original hello: %w", err)
	}
	var frame bridgeFrame
	if err = json.Unmarshal(hello, &frame); err != nil {
		return hello, fmt.Errorf("decode original hello: %w", err)
	}
	if frame.Version != BridgeProtocolVersion || frame.Type != "hello" || frame.ProviderVersion != "claude-agent-sdk@"+ClaudeSDKVersion {
		return hello, fmt.Errorf("unexpected original hello")
	}
	return bytes.Clone(hello), nil
}

func TestScriptedSDKHelloGuards(t *testing.T) {
	valid := fmt.Sprintf("{\"version\":2,\"type\":\"hello\",\"provider_version\":\"claude-agent-sdk@%s\"}\n", ClaudeSDKVersion)
	for _, tc := range []struct {
		name, frame string
		valid       bool
	}{
		{"valid", valid, true},
		{"malformed", "not-json\n", false},
		{"wrong-version", strings.Replace(valid, "2", "1", 1), false},
		{"wrong-provider", strings.Replace(valid, ClaudeSDKVersion, "wrong", 1), false},
		{"missing", "", false},
		{"oversize", strings.Repeat("x", 4097), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			hello, err := scriptedSDKHello(ctx, bufio.NewReader(strings.NewReader(tc.frame)), func() {})
			if (err == nil) != tc.valid || tc.valid && string(hello) != valid {
				t.Fatal(string(hello), err)
			}
		})
	}
	for _, cause := range []string{"cancel", "expiry"} {
		t.Run(cause, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cause == "expiry" {
				var end context.CancelFunc
				ctx, end = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer end()
			}
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				if cause == "cancel" {
					cancel()
				}
			}()
			_, err := scriptedSDKHello(ctx, bufio.NewReader(reader), func() { _ = writer.Close() })
			<-joined
			if err != ctx.Err() || err == nil {
				t.Fatal(err, ctx.Err())
			}
		})
	}
}

func TestScriptedSDKHelloProcessCancellation(t *testing.T) {
	for _, phase := range []string{"missing", "malformed", "cancel"} {
		t.Run(phase, func(t *testing.T) {
			script := "setInterval(() => {}, 1000)"
			if phase == "malformed" {
				script = "process.stdout.write('not-json\\n');setInterval(() => {}, 1000)"
			}
			cmd := exec.CommandContext(t.Context(), "node", "-e", script)
			cmd.Env = providerEnvironment("")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Kill() }()
			bound := 100 * time.Millisecond
			if phase == "malformed" {
				bound = 5 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), bound)
			defer cancel()
			if phase == "cancel" {
				cancel()
				ctx, cancel = context.WithCancel(t.Context())
				defer cancel()
				timer := time.AfterFunc(20*time.Millisecond, cancel)
				defer timer.Stop()
			}
			_, helloErr := scriptedSDKHello(ctx, bufio.NewReader(stdout), func() { _ = cmd.Process.Kill() })
			_ = cmd.Process.Kill()
			exitErr := cmd.Wait()
			if helloErr == nil || exitErr == nil {
				t.Fatal("unready fixture escaped bounded cleanup", helloErr, exitErr)
			}
			if phase == "missing" && helloErr != context.DeadlineExceeded || phase == "cancel" && helloErr != context.Canceled || phase == "malformed" && ctx.Err() != nil {
				t.Fatal(helloErr, ctx.Err())
			}
		})
	}
}
