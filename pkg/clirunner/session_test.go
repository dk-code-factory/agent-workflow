package clirunner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestBridgeContracts(t *testing.T) {
	cases := []struct {
		name, payload string
		wantError     bool
	}{{"complete", `{"type":"session","session_id":"s"}
{"type":"progress","data":{"type":"assistant"}}
{"type":"result","session_id":"s","status":"succeeded","outputs":{"text":"done"}}
`, false}, {"partial", `{"type":"progress"}` + "\n", true}, {"failed", `{"type":"result","status":"failed","error":"gateway refused"}` + "\n", true}, {"malformed", "{bad}\n", true}, {"after_terminal", `{"type":"result","status":"succeeded"}` + "\n" + `{"type":"progress"}` + "\n", true}, {"unknown", `{"type":"future"}` + "\n" + `{"type":"result","status":"succeeded","outputs":{"text":"ok"}}` + "\n", true}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := 0
			var frames bytes.Buffer
			_ = json.NewEncoder(&frames).Encode(map[string]any{"version": BridgeProtocolVersion, "type": "hello", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion})
			for _, line := range strings.Split(strings.TrimSpace(tc.payload), "\n") {
				var frame map[string]any
				if json.Unmarshal([]byte(line), &frame) != nil {
					frames.WriteString(line + "\n")
					continue
				}
				frame["version"] = BridgeProtocolVersion
				_ = json.NewEncoder(&frames).Encode(frame)
			}
			var control bytes.Buffer
			result, err := bridgeTurn(context.Background(), &frames, &bridgeWriter{writer: &control}, map[string]any{}, nil, func(workflows.ProviderEvent) { events++ }, func() {})
			if (err != nil) != tc.wantError {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if tc.name == "complete" && (result.SessionID != "s" || events != 3) {
				t.Fatal(result, events)
			}
		})
	}
}

func TestBridgeRejectsVersionMismatchBeforeSendingTask(t *testing.T) {
	for _, hello := range []string{`{"version":1,"type":"hello"}`, `{"version":2,"type":"hello","provider_version":"unrecognized-sdk"}`, `{"version":2,"type":"progress"}`} {
		var control bytes.Buffer
		_, err := bridgeTurn(context.Background(), strings.NewReader(hello+"\n"), &bridgeWriter{writer: &control}, map[string]any{"prompt": "MUST_NOT_SEND"}, nil, nil, func() {})
		if err == nil || control.Len() != 0 {
			t.Fatalf("mismatch allowed task effects: %s %v", control.String(), err)
		}
	}
}
func TestGatewayReferencesAndEnvironmentIsolation(t *testing.T) {
	t.Setenv("TEST_GATEWAY_KEY", "gateway-secret")
	t.Setenv("GH_TOKEN", "controller-only")
	t.Setenv("SSH_AUTH_SOCK", "controller-socket")
	env := providerEnvironment("TEST_GATEWAY_KEY")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "controller-only") || strings.Contains(joined, "controller-socket") {
		t.Fatal("controller credentials leaked")
	}
	if !strings.Contains(joined, "gateway-secret") {
		t.Fatal("explicit provider credential missing")
	}
}
func TestCodexSessionFakeAppServer(t *testing.T) {
	if os.Getenv("AGENT_WORKFLOW_FAKE_APP_SERVER") == "1" {
		scanner := bufio.NewScanner(os.Stdin)
		encoder := json.NewEncoder(os.Stdout)
		disabled := map[string]bool{}
		turnID := "turn-1"
		for scanner.Scan() {
			var frame struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
				os.Exit(2)
			}
			switch frame.Method {
			case "initialize":
				_ = encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{"userAgent": "codex_cli_rs/0.172.0 (fixture)"}})
			case "account/login/start":
				_ = encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{}})
			case "skills/list":
				if os.Getenv("ISOLATION_FAILURE") == "unknown-list" {
					_ = encoder.Encode(map[string]any{"id": frame.ID, "error": map[string]any{"code": -32601, "message": "unsupported skill discovery"}})
					continue
				}
				cwd := frame.Params["cwds"].([]any)[0].(string)
				if frame.Params["forceReload"] != true {
					os.Exit(6)
				}
				skills := []any{}
				for _, name := range []string{"repo", "user"} {
					path := filepath.Join(cwd, name, "SKILL.md")
					skill := map[string]any{"path": path, "enabled": !disabled[path]}
					if os.Getenv("ISOLATION_FAILURE") == "missing-state" {
						delete(skill, "enabled")
					}
					skills = append(skills, skill)
				}
				entry := map[string]any{"cwd": cwd, "skills": skills, "errors": []any{}}
				if os.Getenv("ISOLATION_FAILURE") == "errors" {
					entry["errors"] = []any{map[string]any{"message": "unreadable skill root"}}
				}
				var data any = []any{entry}
				if os.Getenv("ISOLATION_FAILURE") == "malformed" {
					data = nil
				}
				_ = encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{"data": data}})
			case "skills/config/write":
				path, _ := frame.Params["path"].(string)
				if !filepath.IsAbs(path) || frame.Params["enabled"] != false {
					os.Exit(7)
				}
				if os.Getenv("ISOLATION_FAILURE") != "ineffective" {
					disabled[path] = true
				}
				if os.Getenv("ISOLATION_FAILURE") == "rejected" {
					_ = encoder.Encode(map[string]any{"id": frame.ID, "error": map[string]any{"code": -32601, "message": "unsupported control"}})
				} else if os.Getenv("ISOLATION_FAILURE") == "missing-confirmation" {
					_ = encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{}})
				} else {
					_ = encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{"effectiveEnabled": false}})
				}
			case "thread/start", "thread/resume":
				if len(disabled) != 2 {
					os.Exit(8)
				}
				_ = os.WriteFile("thread-observed", []byte("yes"), 0600)
				if os.Getenv("AGENT_WORKFLOW_FAKE_APP_SERVER_NATIVE_SETTINGS") == "1" {
					if frame.Params["model"] != "definition-model" || !strings.Contains(fmt.Sprint(frame.Params["baseInstructions"]), "Definition instructions.") {
						os.Exit(4)
					}
				}
				if frame.Params["approvalPolicy"] != "never" {
					os.Exit(3)
				}
				thread := map[string]any{"thread": map[string]string{"id": "thread-1"}}
				if mode := os.Getenv("AGENT_WORKFLOW_FAKE_MODEL"); mode != "" {
					if frame.Params["model"] != "alias-request" {
						os.Exit(9)
					}
					if frame.Method == "thread/resume" {
						turnID = "turn-2"
					}
					values := map[string]any{"valid": "resolved-provider-model", "null": nil, "number": 1, "empty": "", "long": strings.Repeat("x", 513), "control": "bad\u0085model", "space": "bad model"}
					if mode != "absent" {
						thread["model"] = values[mode]
					}
					thread["modelProvider"] = "fixture-provider"
					if mode == "foreign" {
						thread["thread"] = map[string]string{"id": "foreign-thread"}
					}
				}
				_ = encoder.Encode(map[string]any{"id": frame.ID, "result": thread})
			case "turn/start":
				if os.Getenv("AGENT_WORKFLOW_FAKE_APP_SERVER_NATIVE_SETTINGS") == "1" {
					if frame.Params["effort"] != "high" || !strings.Contains(fmt.Sprint(frame.Params["input"]), "9007199254740993") {
						os.Exit(5)
					}
				}
				_ = encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{"turn": map[string]string{"id": turnID}}})
				if os.Getenv("AGENT_WORKFLOW_FAKE_APP_SERVER_INTERRUPT") != "" {
					_ = encoder.Encode(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": "thread-1", "turn": map[string]any{"id": turnID}}})
					_ = encoder.Encode(map[string]any{"method": "thread/tokenUsage/updated", "params": map[string]any{"threadId": "thread-1", "tokenUsage": map[string]any{"total": map[string]int{"inputTokens": 10, "outputTokens": 2}}}})
					continue
				}
				_ = encoder.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "background-thread", "turn": map[string]string{"id": "background-turn", "status": "completed"}}})
				_ = encoder.Encode(map[string]any{"method": "future/event", "params": map[string]any{}})
				_ = encoder.Encode(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "thread-1", "turnId": turnID, "item": map[string]string{"type": "agentMessage", "text": "done"}}})
				if failure := os.Getenv("AGENT_WORKFLOW_FAKE_APP_SERVER_FAILURE"); failure != "" {
					message := "ordinary provider rejection"
					if failure == "authentication" {
						message = "401 invalid OAuth token"
					}
					_ = encoder.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread-1", "turn": map[string]any{"id": turnID, "status": "failed", "error": map[string]string{"message": message}}}})
					continue
				}
				_ = encoder.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread-1", "turn": map[string]string{"id": turnID, "status": "completed"}}})
			case "turn/interrupt":
				_ = os.WriteFile("interrupt-observed", []byte("yes"), 0600)
				_ = encoder.Encode(map[string]any{"id": frame.ID, "result": map[string]any{}})
				_ = encoder.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread-1", "turn": map[string]string{"id": turnID, "status": "interrupted"}}})
			default:
				if frame.ID != 0 {
					_ = encoder.Encode(map[string]any{"id": frame.ID, "error": map[string]any{"code": -32601, "message": "unsupported fixture method"}})
				}
			}
		}
		os.Exit(0)
	}
	// A small executable wrapper selects this test inside the supervised process.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fake := filepath.Join(root, "fake-codex")
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(self, "'", "'\\''") + "' -test.run=^TestCodexSessionFakeAppServer$\n"
	if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_WORKFLOW_FAKE_APP_SERVER", "1")
	// Native auth intentionally passes only known auth environment. Use a wrapper
	// that sets this test-only selector; it is not part of the production env.
	script = "#!/bin/sh\nexport AGENT_WORKFLOW_FAKE_APP_SERVER=1\nexec '" + strings.ReplaceAll(self, "'", "'\\''") + "' -test.run=^TestCodexSessionFakeAppServer$\n"
	_ = os.WriteFile(fake, []byte(script), 0700)
	authFile := filepath.Join(root, "provider-auth.json")
	if err = os.WriteFile(authFile, []byte(`{"tokens":{"access_token":"FAKE_NATIVE_ACCESS_TOKEN","account_id":"fixture-account"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"a": {Provider: "codex-app-server", Command: fake, Authentication: Authentication{Mode: "native", CredentialFile: authFile}}}}}
	result, err := runner.RunTurn(context.Background(), workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "a", Prompt: "$repo $user $skill-creator task"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != workflows.RunStatusSucceeded || result.SessionID != "thread-1" || result.Outputs["text"] != "done" {
		t.Fatal(result)
	}
	result, err = runner.RunTurn(context.Background(), workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "a", Prompt: "follow up"}, SessionID: result.SessionID}, nil)
	if err != nil || result.SessionID != "thread-1" {
		t.Fatal(result, err)
	}
}

func TestCodexIsolationFailurePreventsThreadAndTurn(t *testing.T) {
	for _, scenario := range []string{"malformed", "errors", "missing-state", "unknown-list", "rejected", "ineffective", "missing-confirmation"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			fake := filepath.Join(root, "fake-codex")
			script := "#!/bin/sh\nexport AGENT_WORKFLOW_FAKE_APP_SERVER=1\nexport ISOLATION_FAILURE=" + scenario + "\nexec '" + strings.ReplaceAll(self, "'", "'\\''") + "' -test.run=^TestCodexSessionFakeAppServer$\n"
			if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			auth := filepath.Join(root, "auth-fixture.json")
			if err = os.WriteFile(auth, []byte(`{"tokens":{"access_token":"FAKE","account_id":"fixture"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			r := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"a": {Provider: "codex-app-server", Command: fake, Authentication: Authentication{Mode: "native", CredentialFile: auth}}}}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err = r.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "a", Prompt: "$repo $user"}}, nil)
			if err == nil || !strings.Contains(err.Error(), "skill isolation") {
				t.Fatalf("not rejected: %v", err)
			}
			if _, err = os.Stat(filepath.Join(root, "thread-observed")); !os.IsNotExist(err) {
				t.Fatal("thread started before isolation")
			}
		})
	}
}

func TestNonzeroClaudeRetainsStdoutDiagnostics(t *testing.T) {
	root := t.TempDir()
	fake := filepath.Join(root, "claude")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":true,\"result\":\"401 invalid OAuth token\"}'\nexit 1\n"
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"a": {Provider: "claude-cli", Command: fake}}}}
	out, err := r.RunAgent(context.Background(), workflows.AgentRequest{AgentID: "a", Prompt: "hello"})
	if err == nil || !strings.Contains(err.Error(), "401 invalid OAuth token") || out["stdout"] == nil {
		t.Fatal("stdout failure was lost", out, err)
	}
}

func TestNativeCompatibilityEnvironmentExcludesControllerCredentials(t *testing.T) {
	t.Setenv("GH_TOKEN", "controller-gh")
	t.Setenv("GITHUB_TOKEN", "controller-github")
	t.Setenv("SSH_AUTH_SOCK", "controller-agent")
	t.Setenv("ANTHROPIC_API_KEY", "provider-native")
	t.Setenv("EXTERNAL_MCP_TOKEN", "broker-only")
	joined := strings.Join(nativeProviderEnvironment(Agent{Provider: "claude-cli"}), "\n")
	for _, value := range []string{"controller-gh", "controller-github", "controller-agent", "broker-only"} {
		if strings.Contains(joined, value) {
			t.Fatal("controller authority forwarded to native worker")
		}
	}
	if !strings.Contains(joined, "ANTHROPIC_API_KEY=provider-native") {
		t.Fatal("provider-owned native authentication removed")
	}
}

func TestCodexGracefulInterruptionRetainsPartialUsage(t *testing.T) {
	root := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(root, "fake-codex")
	script := "#!/bin/sh\nexport AGENT_WORKFLOW_FAKE_APP_SERVER=1\nexport AGENT_WORKFLOW_FAKE_APP_SERVER_INTERRUPT=1\nexec '" + strings.ReplaceAll(self, "'", "'\\''") + "' -test.run=^TestCodexSessionFakeAppServer$\n"
	if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	authFile := filepath.Join(root, "auth.json")
	if err = os.WriteFile(authFile, []byte(`{"tokens":{"access_token":"fixture-access","account_id":"fixture-account"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"a": {Provider: "codex-app-server", Command: fake, Authentication: Authentication{Mode: "native", CredentialFile: authFile}}}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel only after the usage observation, so the asynchronous reader has
	// already learned the active turn and retained its partial counters.
	finished := make(chan struct{})
	var result workflows.SessionResult
	var runErr error
	go func() {
		defer close(finished)
		result, runErr = runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "a", Prompt: "wait"}}, func(event workflows.ProviderEvent) {
			if event.Type == "thread/tokenUsage/updated" {
				cancel()
			}
		})
	}()
	select {
	case <-finished:
	case <-time.After(7 * time.Second):
		t.Fatal("graceful interruption stalled")
	}
	if !errors.Is(runErr, context.Canceled) || result.SessionID != "thread-1" || result.Outputs["usage"] == nil {
		t.Fatalf("interruption lost identity or usage: %+v %v", result, runErr)
	}
	if _, err = os.Stat(filepath.Join(root, "interrupt-observed")); err != nil {
		t.Fatal("provider interrupt handshake was not sent", err)
	}
}

func TestNativeCodexDefinitionSettingsAndTypedInput(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fake := filepath.Join(root, "fake-codex")
	script := "#!/bin/sh\nexport AGENT_WORKFLOW_FAKE_APP_SERVER=1 AGENT_WORKFLOW_FAKE_APP_SERVER_NATIVE_SETTINGS=1\nexec '" + strings.ReplaceAll(self, "'", "'\\''") + "' -test.run=^TestCodexSessionFakeAppServer$\n"
	if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKFLOW_NATIVE_FIXTURE_KEY", "local-fixture-key")
	runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"codex": {Provider: "codex-app-server", Command: fake, Authentication: Authentication{Mode: "api-key", CredentialEnv: "WORKFLOW_NATIVE_FIXTURE_KEY"}}}}}
	definition := &workflows.AgentDefinition{Name: "native", Description: "Fixture", DeveloperInstructions: "Definition instructions.", Model: "definition-model", ReasoningEffort: "high"}
	admitted, err := runner.AdmitNativeTask(definition)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.RunTurn(context.Background(), workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "codex", Prompt: "Task", Definition: admitted, Input: map[string]any{"number": json.Number("9007199254740993")}}}, nil)
	if err != nil || result.Outputs["text"] != "done" {
		t.Fatal(result, err)
	}
	for _, role := range []Agent{{Provider: "claude-sdk"}, {Provider: "codex-app-server", Tools: []string{}}, {Provider: "codex-app-server", MCPGrants: []workflows.ToolGrant{{Server: "engine", Tool: "worker_spawn"}}}} {
		runner.Config.Agents["codex"] = role
		if _, err = runner.AdmitNativeTask(definition); err == nil {
			t.Fatal("unsupported runtime accepted", role)
		}
	}
}

func TestNativeCodexTerminalFailureClassificationAndPartialResult(t *testing.T) {
	for _, kind := range []string{"provider", "authentication"} {
		t.Run(kind, func(t *testing.T) {
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			fake := filepath.Join(root, "fake-codex")
			script := "#!/bin/sh\nexport AGENT_WORKFLOW_FAKE_APP_SERVER=1\nexport AGENT_WORKFLOW_FAKE_APP_SERVER_FAILURE=" + kind + "\nexec '" + strings.ReplaceAll(self, "'", "'\\''") + "' -test.run=^TestCodexSessionFakeAppServer$\n"
			if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WORKFLOW_TERMINAL_FIXTURE_KEY", "local-fixture-key")
			runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"codex": {Provider: "codex-app-server", Command: fake, Authentication: Authentication{Mode: "api-key", CredentialEnv: "WORKFLOW_TERMINAL_FIXTURE_KEY"}}}}}
			result, err := runner.RunTurn(context.Background(), workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "codex", Prompt: "Task"}}, nil)
			want := "provider_failure"
			if kind == "authentication" {
				want = "authentication"
			}
			if err == nil || workflows.FailureClass(err) != want || result.Outputs["text"] != "done" || result.SessionID != "thread-1" || result.ProviderStatus != "failed" {
				t.Fatalf("terminal evidence or classification changed: %+v %v", result, err)
			}
		})
	}
}

func TestNativeProviderEnvironmentSeparatesCredentials(t *testing.T) {
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "claude-only")
	t.Setenv("CODEX_HOME", "codex-only")
	t.Setenv("CLAUDE_CONFIG_DIR", "claude-config-only")
	t.Setenv("OPENAI_API_KEY", "openai-only")
	t.Setenv("GH_TOKEN", "github-only")
	for _, provider := range []string{"claude-cli", "codex-cli"} {
		env := strings.Join(nativeProviderEnvironment(Agent{Provider: provider}), "\n")
		forbidden := []string{"github-only"}
		expected := "claude-only"
		if provider == "claude-cli" {
			forbidden = append(forbidden, "codex-only", "openai-only")
		} else {
			forbidden = append(forbidden, "claude-only", "claude-config-only")
			expected = "codex-only"
		}
		if !strings.Contains(env, expected) {
			t.Fatal("missing provider's own credential route", env)
		}
		for _, value := range forbidden {
			if strings.Contains(env, value) {
				t.Fatalf("%s received %s", provider, value)
			}
		}
	}
}

func TestNativeClaudeAdmissionRejectsUnsupportedOptionsBeforeLaunch(t *testing.T) {
	runner := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": {Provider: "claude-sdk", Model: "gateway/model-alias", Command: "/must-not-launch"}}}}
	definition := &workflows.AgentDefinition{Name: "fixture"}
	admitted, err := runner.AdmitNativeTask(definition)
	if err != nil || admitted.Model != "gateway/model-alias" {
		t.Fatalf("portable definition: %+v %v", admitted, err)
	}
	if definition.Model != "" {
		t.Fatal("admission mutated source definition")
	}
	definition.ReasoningEffort = "high"
	if _, err := runner.AdmitNativeTask(definition); err == nil {
		t.Fatal("Claude reasoning silently accepted")
	}
	_, err = runner.RunTurn(context.Background(), workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "native", Definition: definition}}, nil)
	if err == nil || !strings.Contains(err.Error(), "reasoning-effort") {
		t.Fatalf("did not reject before provider launch: %v", err)
	}
	definition.ReasoningEffort = ""
	if err := runner.AdmitNativeOutput(&workflows.AgentOutputContract{Schema: map[string]any{"properties": map[string]any{"__proto__": map[string]any{"type": "string"}}}}); err == nil {
		t.Fatal("unsupported Claude schema accepted")
	}
	runner.Config.Agents["native"] = Agent{Provider: "codex-app-server"}
	if err := runner.AdmitNativeOutput(&workflows.AgentOutputContract{Format: "json", RepairAttempts: 1}); err == nil {
		t.Fatal("unsupported Codex repair accepted")
	}
	if err := runner.AdmitNativeOutput(&workflows.AgentOutputContract{Format: "json"}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeSessionRejectsDifferentAdmittedRuntimeRole(t *testing.T) {
	runner := &Runner{Config: Config{AgentRuntime: "selected", Agents: map[string]Agent{"selected": {Provider: "claude-sdk"}, "other": {Provider: "claude-sdk", Command: "/must-not-launch"}}}}
	_, err := runner.RunTurn(context.Background(), workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "other", Definition: &workflows.AgentDefinition{Name: "fixture"}}}, nil)
	if err == nil || !strings.Contains(err.Error(), "runtime role binding changed") {
		t.Fatalf("misbound native request accepted: %v", err)
	}
}

// SAME expected-success precursor: actual original runner, supervised fake app-server.
func TestCodexProviderModelObservation(t *testing.T) {
	for _, mode := range []string{"valid", "absent", "null", "number", "empty", "long", "control", "space", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			fake := filepath.Join(root, "fake-codex")
			script := "#!/bin/sh\nexport AGENT_WORKFLOW_FAKE_APP_SERVER=1 AGENT_WORKFLOW_FAKE_MODEL=" + mode + "\nexec '" + strings.ReplaceAll(self, "'", "'\\''") + "' -test.run=^TestCodexSessionFakeAppServer$\n"
			if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			auth := filepath.Join(root, "provider-auth.json")
			if err = os.WriteFile(auth, []byte(`{"tokens":{"access_token":"FAKE_NATIVE_ACCESS_TOKEN","account_id":"fixture-account"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"a": {Provider: "codex-app-server", Command: fake, Model: "alias-request", Authentication: Authentication{Mode: "native", CredentialFile: auth}}}}}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			sessions := []string{"", "thread-1"}
			if mode == "foreign" {
				sessions = []string{"thread-1"}
			}
			for i, session := range sessions {
				result, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "a", Prompt: "model observation fixture"}, SessionID: session}, nil)
				if mode == "foreign" && session != "" {
					if err == nil {
						t.Fatal("foreign resume accepted")
					}
					continue
				}
				if err != nil || result.Status != workflows.RunStatusSucceeded || result.Outputs["text"] != "done" {
					t.Fatalf("original turn failed: %+v %v", result, err)
				}
				if mode != "valid" {
					if _, ok := result.Outputs["provider_model_observation"]; ok {
						t.Fatal("invalid/absent model invented observation", mode)
					}
					continue
				}
				source, turn := "thread/start.model", "turn-1"
				if i == 1 {
					source, turn = "thread/resume.model", "turn-2"
				}
				assertProviderModelObservation(t, result.Outputs["provider_model_observation"], map[string]any{"version": 1, "provider": "codex-app-server", "scope": "thread_configuration", "source": source, "model": "resolved-provider-model", "provider_version": "codex_cli_rs/0.172.0 (fixture)", "session_id": "thread-1", "turn_id": turn})
			}
		})
	}
}

func assertProviderModelObservation(t *testing.T, actual any, expected map[string]any) {
	t.Helper()
	got, err := json.Marshal(actual)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(expected)
	if !bytes.Equal(got, want) {
		t.Fatalf("actual provider model observation differs: got %s want %s", got, want)
	}
}

func TestBridgeProviderModelObservation(t *testing.T) {
	valid := map[string]any{"version": 1, "provider": "claude-sdk", "scope": "last_parent_response", "source": "sdk.assistant.message.model", "model": "response-model", "response_id": "msg-1"}
	for _, mode := range []string{"valid", "absent", "spoof", "duplicate", "foreign", "requested-session", "source", "provider", "scope", "version", "bool-version", "extra", "empty", "long", "control", "id", "before-session", "after-terminal"} {
		t.Run(mode, func(t *testing.T) {
			data := map[string]any{}
			for k, v := range valid {
				data[k] = v
			}
			session := "s"
			input := map[string]any{}
			switch mode {
			case "foreign":
				session = "foreign"
			case "requested-session":
				input["session_id"] = "foreign"
			case "source":
				data["source"] = "request.model"
			case "provider":
				data["provider"] = "codex-app-server"
			case "scope":
				data["scope"] = "all_responses"
			case "version":
				data["version"] = 2
			case "bool-version":
				data["version"] = true
			case "extra":
				data["extra"] = false
			case "empty":
				data["model"] = ""
			case "long":
				data["model"] = strings.Repeat("x", 513)
			case "control":
				data["model"] = "bad\u0085model"
			case "id":
				data["response_id"] = ""
			}
			var frames, control bytes.Buffer
			enc := json.NewEncoder(&frames)
			_ = enc.Encode(map[string]any{"version": 2, "type": "hello", "provider_version": "claude-agent-sdk@" + ClaudeSDKVersion})
			if mode != "before-session" {
				_ = enc.Encode(map[string]any{"version": 2, "type": "session", "session_id": "s"})
			}
			observation := map[string]any{"version": 2, "type": "provider_model_observation", "session_id": session, "data": data}
			if mode != "absent" && mode != "spoof" && mode != "after-terminal" {
				_ = enc.Encode(observation)
			}
			if mode == "duplicate" {
				_ = enc.Encode(observation)
			}
			_ = enc.Encode(map[string]any{"version": 2, "type": "result", "session_id": "s", "status": "succeeded", "outputs": map[string]any{"text": "done", "provider_model_observation": map[string]any{"model": "forged-terminal"}}})
			if mode == "after-terminal" {
				_ = enc.Encode(observation)
			}
			stopped := 0
			result, err := bridgeTurn(context.Background(), &frames, &bridgeWriter{writer: &control}, input, nil, nil, func() { stopped++ })
			if stopped != 1 {
				t.Fatal("original cleanup not called", stopped)
			}
			if mode != "valid" && mode != "absent" && mode != "spoof" {
				if err == nil {
					t.Fatal("invalid metadata accepted", mode)
				}
				return
			}
			if err != nil || result.Status != workflows.RunStatusSucceeded || result.Outputs["text"] != "done" {
				t.Fatal(result, err)
			}
			if mode != "valid" {
				if _, ok := result.Outputs["provider_model_observation"]; ok {
					t.Fatal("terminal invented evidence")
				}
				return
			}
			expected := map[string]any{}
			for k, v := range valid {
				expected[k] = v
			}
			expected["session_id"] = "s"
			expected["provider_version"] = "claude-agent-sdk@" + ClaudeSDKVersion
			assertProviderModelObservation(t, result.Outputs["provider_model_observation"], expected)
		})
	}
}
