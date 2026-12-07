package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func (r *Runner) codexTurn(ctx context.Context, agent Agent, req workflows.SessionRequest, emit func(workflows.ProviderEvent)) (result workflows.SessionResult, returnErr error) {
	if agent.ManagedBuild != nil {
		return r.codexManagedTurn(ctx, agent, req, emit)
	}
	result = workflows.SessionResult{SessionID: req.SessionID}
	if len(agent.Args) > 0 {
		return result, fmt.Errorf("app-server raw arguments are unsupported; use explicit managed fields")
	}
	if req.RepairOnly {
		return result, fmt.Errorf("app-server tool-free repair is unverified; use output.repair-attempts: 0")
	}
	hasBrokerTools := req.Tools != nil && req.Tools.Binding != nil && len(req.Tools.Binding.Catalog()) > 0
	if hasBrokerTools || agent.Tools != nil {
		return result, fmt.Errorf("Codex managed tool subsets are not certified for upstream 0.173.0")
	}
	workspace := r.Workspace
	if agent.Workspace != "" {
		workspace = agent.Workspace
	}
	if req.Workspace != "" {
		workspace = req.Workspace
	}
	absoluteWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return result, err
	}
	workspace = absoluteWorkspace
	command := agent.Command
	if command == "" {
		command = "codex"
	}
	args := codexSessionArgs(req.Skill != nil)
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = workspace
	cmd.Env = providerEnvironment("")
	state, err := providerStateDir(r.Workspace, "codex", req)
	if err != nil {
		return result, err
	}
	cmd.Env = append(cmd.Env, "CODEX_HOME="+state, "HOME="+filepath.Join(state, "home"))
	if agent.Authentication.Mode == "native" {
		err = referenceNativeCodexAuth(state, agent)
		if err != nil {
			return result, err
		}
	} else if agent.Authentication.Mode != "api-key" {
		return result, fmt.Errorf("codex-app-server requires explicit native or api-key authentication")
	}
	stdout, stdin, closePipes, err := codexSessionPipes(cmd)
	if err != nil {
		return result, err
	}
	defer closePipes()
	var stderr boundedBuffer
	cmd.Stderr = &stderr
	cleanup, err := superviseContainer(ctx, cmd, agent, workspace, state, false)
	if err != nil {
		return result, err
	}
	defer cleanup()
	// Cancellation may overlap Wait. The supervisor's cancellation callback
	// requests termination without inspecting command state or finalizing records.
	guardianCancel := cmd.Cancel
	if guardianCancel == nil {
		return result, fmt.Errorf("supervisor cancellation is unavailable")
	}
	control := newCodexControl(func() { _ = guardianCancel() })
	defer control.stop.finish()
	cmd.Cancel = control.interrupt
	if err = cmd.Start(); err != nil {
		return result, err
	}
	rpc := newAppRPC(context.WithoutCancel(ctx), stdout, stdin, codexRequestHandler(agent, req, control), control.notify)
	control.mu.Lock()
	control.rpc = rpc
	control.mu.Unlock()
	defer func() {
		control.finish(ctx)
		cleanup()
		rpc.Close()
		waitErr := cmd.Wait()
		if cmd.ProcessState != nil && (cmd.ProcessState.ExitCode() == 125 || cmd.ProcessState.ExitCode() < 0) {
			returnErr = errors.Join(returnErr, fmt.Errorf("%w: %v", process.ErrCleanup, waitErr))
		}
		if ctx.Err() != nil {
			returnErr = errors.Join(returnErr, ctx.Err())
		}
	}()
	initializeResult, initErr := rpc.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "agent-workflow", "version": buildinfo.Version}, "capabilities": map[string]bool{"experimentalApi": hasBrokerTools || req.Skill != nil}})
	if initErr != nil {
		return result, initErr
	}
	var initializeInfo map[string]any
	_ = json.Unmarshal(initializeResult, &initializeInfo)
	result.ProviderVersion, _ = initializeInfo["userAgent"].(string)
	if err = verifyCodexHandshake(result.ProviderVersion); err != nil {
		return result, err
	}
	if err = rpc.write(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return result, err
	}
	if req.Skill != nil {
		raw, e := rpc.call("config/read", map[string]any{"cwd": workspace, "includeLayers": true})
		if e != nil {
			return result, fmt.Errorf("selected-skill retry control readback: %w", e)
		}
		if e = verifyCodexSkillRetryConfig(raw, agent.Command != ""); e != nil {
			return result, e
		}
	}
	if agent.Authentication.Mode == "api-key" {
		key, ok := os.LookupEnv(agent.Authentication.CredentialEnv)
		if !ok || key == "" {
			return result, fmt.Errorf("Codex credential reference unavailable")
		}
		if _, err = rpc.call("account/login/start", map[string]any{"type": "apiKey", "apiKey": key}); err != nil {
			return result, err
		}
	}

	sandbox := agent.Sandbox
	if sandbox == "" || req.RepairOnly {
		sandbox = "read-only"
	}
	model := agent.Model
	if req.Model != "" {
		model = req.Model
	}
	if agent.Execution.Mode == "container" {
		workspace = "/workspace"
	}
	params := map[string]any{"cwd": workspace, "approvalPolicy": "never", "sandbox": sandbox, "baseInstructions": agent.InstructionText}
	if model != "" {
		params["model"] = model
	}
	if hasBrokerTools {
		dynamic := []map[string]any{}
		for _, d := range req.Tools.Binding.Catalog() {
			dynamic = append(dynamic, map[string]any{"type": "function", "name": workflows.ToolWireName(d), "description": d.Description, "inputSchema": d.InputSchema, "deferLoading": false})
		}
		params["dynamicTools"] = dynamic
	}
	selectedEntry := ""
	if req.Skill != nil {
		if req.SkillRoot == "" || !filepath.IsAbs(req.SkillRoot) {
			return result, fmt.Errorf("skill requires verified retained root")
		}
		params["modelProvider"] = codexSkillProvider
		selectedEntry = filepath.Join(req.SkillRoot, filepath.FromSlash(req.Skill.Binding.Entry))
		if _, err = rpc.call("skills/extraRoots/set", map[string]any{"extraRoots": []string{req.SkillRoot}}); err != nil {
			return result, fmt.Errorf("register retained skill: %w", err)
		}
		if req.SessionID == "" {
			params["experimentalRawEvents"] = true
		}
	}
	method := "thread/start"
	if req.SessionID != "" {
		method = "thread/resume"
		params["threadId"] = req.SessionID
	}
	if err = isolateCodexSelectedSkill(rpc, workspace, selectedEntry); err != nil {
		return result, err
	}
	raw, err := rpc.call(method, params)
	if err != nil {
		return result, err
	}
	var thread struct {
		ModelProvider string          `json:"modelProvider"`
		Model         json.RawMessage `json:"model"`
		Thread        struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err = json.Unmarshal(raw, &thread); err != nil || thread.Thread.ID == "" {
		return result, fmt.Errorf("app-server returned no thread ID")
	}
	if req.Skill != nil && thread.ModelProvider != codexSkillProvider {
		return result, fmt.Errorf("selected-skill provider retry policy changed")
	}
	if req.SessionID != "" && thread.Thread.ID != req.SessionID {
		return result, fmt.Errorf("app-server returned an unexpected resumed thread identity")
	}
	result.SessionID = thread.Thread.ID
	control.setThread(result.SessionID)
	if emit != nil {
		emit(workflows.ProviderEvent{Type: "session", SessionID: result.SessionID})
	}
	inputs := []any{map[string]any{"type": "text", "text": req.Prompt}}
	if req.Skill != nil {
		inputs = append(inputs, map[string]any{"type": "skill", "name": req.Skill.Binding.Name, "path": selectedEntry})
	}
	turn := map[string]any{"threadId": result.SessionID, "input": inputs}
	if req.Definition != nil && req.Definition.ReasoningEffort != "" {
		turn["effort"] = req.Definition.ReasoningEffort
	}
	if req.Output != nil {
		turn["outputSchema"] = req.Output.Schema
	}
	turnResult, startErr := rpc.call("turn/start", turn)
	if startErr != nil {
		return result, startErr
	}
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err = json.Unmarshal(turnResult, &started); err != nil || started.Turn.ID == "" {
		return result, fmt.Errorf("app-server returned no turn identity")
	}
	control.setTurn(started.Turn.ID)
	var observedModel string
	var modelObservation map[string]any
	if utf8.Valid(thread.Model) && json.Unmarshal(thread.Model, &observedModel) == nil && providerModelLiteral(observedModel, 512) && providerModelLiteral(result.SessionID, 256) && providerModelLiteral(started.Turn.ID, 256) && len(result.ProviderVersion) <= 256 {
		// Upstream ThreadStart/ResumeResponse reports server-resolved thread
		// configuration, independently of the requested model or token routing.
		modelObservation = map[string]any{"version": 1, "provider": "codex-app-server", "scope": "thread_configuration", "source": method + ".model", "model": observedModel, "provider_version": result.ProviderVersion, "session_id": result.SessionID, "turn_id": started.Turn.ID}
		if raw, err := json.Marshal(modelObservation); err != nil || len(raw) > 2048 {
			modelObservation = nil
		}
	}
	result.Outputs = map[string]any{"text": "", "response": "", "provider": "codex-app-server", "provider_version": result.ProviderVersion, "session_id": result.SessionID}
	if modelObservation != nil {
		result.Outputs["provider_model_observation"] = modelObservation
	}
	text := ""
	var usage any
	for {
		frame, readErr := rpc.next()
		if readErr != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			return result, readErr
		}
		var payload map[string]any
		if len(frame.Params) > 0 {
			if err = json.Unmarshal(frame.Params, &payload); err != nil {
				return result, err
			}
		}
		if identity, ok := payload["threadId"].(string); ok && identity != result.SessionID {
			continue
		}
		if identity, ok := payload["turnId"].(string); ok && identity != started.Turn.ID {
			continue
		}
		if frame.Method == "error" && req.Skill != nil && payload["willRetry"] == true {
			if payload["threadId"] != result.SessionID || payload["turnId"] != started.Turn.ID {
				return result, fmt.Errorf("selected-skill retry omitted original turn identity")
			}
			raw, _ := json.Marshal(map[string]any{"method": frame.Method, "params": payload})
			digest := sha256.Sum256(raw)
			result.Outputs["usage_incomplete"] = true
			result.Outputs["native_attempt_error"] = payload
			if emit != nil {
				emit(workflows.ProviderEvent{Type: "skill_attempt_uncertainty", SessionID: result.SessionID, Data: map[string]any{"key": fmt.Sprintf("retry:%x", digest), "session_id": result.SessionID, "turn_id": started.Turn.ID, "provider": "codex-app-server", "raw": json.RawMessage(raw)}})
			}
			interruptCtx, cancelInterrupt := context.WithTimeout(context.Background(), time.Second)
			_, _ = rpc.callContext(interruptCtx, "turn/interrupt", map[string]any{"threadId": result.SessionID, "turnId": started.Turn.ID})
			cancelInterrupt()
			return result, fmt.Errorf("selected-skill native retry left original usage/effects uncertain")
		}
		if frame.Method == "rawResponseItem/completed" && req.Skill != nil {
			observation, skillErr := codexSkillObservationWithDiagnostics(req, result.SessionID, started.Turn.ID, frame.Params, &result)
			if skillErr != nil {
				return result, skillErr
			}
			if observation != nil && emit != nil {
				data, _ := json.Marshal(observation)
				var value map[string]any
				_ = json.Unmarshal(data, &value)
				emit(workflows.ProviderEvent{Type: "skill_evidence", SessionID: result.SessionID, Data: value})
			}
		}
		if frame.Method == "item/completed" || frame.Method == "turn/completed" {
			if identity, ok := payload["threadId"].(string); !ok || identity == "" {
				return result, fmt.Errorf("app-server notification omitted thread identity")
			}
		}
		if frame.Method == "item/completed" {
			item, _ := payload["item"].(map[string]any)
			if item["type"] == "agentMessage" {
				if s, ok := item["text"].(string); ok {
					text = s
					result.Outputs["text"] = text
					result.Outputs["response"] = text
				}
			}
		}
		if frame.Method == "thread/tokenUsage/updated" {
			usage = payload["tokenUsage"]
			result.Outputs["usage"] = usage
			result.Outputs["usage_incomplete"] = true
			if emit != nil {
				emit(workflows.ProviderEvent{Type: "usage", SessionID: result.SessionID, Data: map[string]any{"usage": usage, "observation_key": "turn"}})
			}
		}
		if frame.Method == "turn/completed" {
			turn, _ := payload["turn"].(map[string]any)
			identity, _ := turn["id"].(string)
			if identity == "" {
				return result, fmt.Errorf("app-server notification omitted turn identity")
			}
			if identity != started.Turn.ID {
				continue
			}
			status, _ := turn["status"].(string)
			result.Status = status
			result.ProviderStatus = status
			result.Outputs["provider_status"] = status
			if status != "completed" {
				cause, _ := json.Marshal(turn["error"])
				failure := fmt.Errorf("Codex terminal status %s: %s", status, cause)
				if workflows.FailureClass(failure) == "execution" {
					failure = fmt.Errorf("%w: %v", workflows.ErrProviderFailure, failure)
				}
				return result, failure
			}
			result.Status = workflows.RunStatusSucceeded
			result.Outputs = map[string]any{"text": text, "response": text, "usage": usage, "provider": "codex-app-server", "provider_status": status, "provider_version": result.ProviderVersion, "session_id": result.SessionID}
			if modelObservation != nil {
				result.Outputs["provider_model_observation"] = modelObservation
			}
			return result, nil
		}
		if emit != nil && frame.Method != "" && len(frame.ID) == 0 {
			emit(workflows.ProviderEvent{Type: frame.Method, SessionID: result.SessionID})
		}
	}
}

func codexSessionArgs(selected bool) []string {
	args := []string{"app-server", "--config", "project_doc_max_bytes=0", "--config", `cli_auth_credentials_store="file"`, "--config", "skills.bundled.enabled=false", "--config", "skills.include_instructions=false", "--config", "features.plugins=false"}
	if selected {
		args = append(args, "--config", "agents.enabled=false", "--config", "features.multi_agent=false", "--config", "features.multi_agent_v2=false")
		args = append(args, codexSkillRetryArgs()...)
	}
	return args
}

// The optional observation is a bounded literal, never an expression or a
// substitute for absent provider evidence. This also bounds receipt identities.
func providerModelLiteral(value string, limit int) bool {
	if value == "" || len(value) > limit || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}
