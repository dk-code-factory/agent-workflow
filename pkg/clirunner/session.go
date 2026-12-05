package clirunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func (r *Runner) Capabilities(id string) (workflows.ProviderCapabilities, error) {
	a, ok := r.Config.Agents[id]
	if !ok {
		return workflows.ProviderCapabilities{}, fmt.Errorf("unknown agent %s", id)
	}
	switch a.Provider {
	case "claude-sdk":
		if a.Execution.Mode != "container" {
			if err := verifySDKBridge(a); err != nil {
				return workflows.ProviderCapabilities{}, err
			}
		}
		return workflows.ProviderCapabilities{Sessions: true, Resume: true, Interrupt: true, StructuredOutput: true, ManagedPolicy: true}, nil
	case "codex-app-server":
		if a.ManagedBuild != nil {
			if err := validateManagedBuildRole(a); err != nil {
				return workflows.ProviderCapabilities{}, err
			}
			return workflows.ProviderCapabilities{Sessions: true, Resume: true, Interrupt: true, StructuredOutput: true, ManagedPolicy: true}, nil
		}
		return workflows.ProviderCapabilities{Sessions: true, Resume: true, Interrupt: true, StructuredOutput: true}, nil
	case "claude", "claude-cli", "codex", "codex-cli":
		return workflows.ProviderCapabilities{Interrupt: true, StructuredOutput: true}, nil
	default:
		return workflows.ProviderCapabilities{}, fmt.Errorf("unsupported provider %s", a.Provider)
	}
}

// ValidateConversationOutput rejects contracts the provider cannot transport.
func (r *Runner) ValidateConversationOutput(id string, schema map[string]any) error {
	agent, ok := r.Config.Agents[id]
	if !ok {
		return fmt.Errorf("unknown agent %s", id)
	}
	return validateConversationOutput(id, agent, schema)
}

func validateConversationOutput(id string, agent Agent, schema map[string]any) error {
	if agent.Provider != "claude-sdk" {
		return nil
	}
	var unsupported func(any) bool
	unsupported = func(value any) bool {
		switch value := value.(type) {
		case map[string]any:
			for key, child := range value {
				if key == "__proto__" {
					return true
				}
				if unsupported(child) {
					return true
				}
			}
		case []any:
			for _, child := range value {
				if unsupported(child) {
					return true
				}
			}
		}
		return false
	}
	var requiresUnsupported func(map[string]any) bool
	requiresUnsupported = func(schema map[string]any) bool {
		if names, ok := schema["required"].([]any); ok {
			for _, name := range names {
				if name == "__proto__" {
					return true
				}
			}
		}
		if properties, ok := schema["properties"].(map[string]any); ok {
			for _, raw := range properties {
				if child, ok := raw.(map[string]any); ok && requiresUnsupported(child) {
					return true
				}
			}
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if child, ok := schema[key].(map[string]any); ok && requiresUnsupported(child) {
				return true
			}
		}
		return false
	}
	if unsupported(schema) || requiresUnsupported(schema) {
		return fmt.Errorf("agent %s: Claude SDK conversation output cannot declare __proto__ properties", id)
	}
	return nil
}

// isolateRepairTurn is shared by session transport preparation. It retains
// engine invocation ownership while removing task authority and history.
func isolateRepairTurn(agent Agent, req workflows.SessionRequest) (Agent, workflows.SessionRequest) {
	if req.RepairOnly {
		// A formatting repair is a fresh, tool-free operation. In particular a
		// native task's retained definition/input/session must not restore its
		// original task context into the repair request.
		if req.Model == "" && req.Definition != nil {
			req.Model = req.Definition.Model
		}
		req.SessionID = ""
		req.Definition = nil
		req.Input = nil
		req.Tools = nil
		req.Output = nil // schema validation belongs to the engine, without SDK tools
		agent.InstructionText = "Format the supplied repair data as JSON. Do not execute tools or perform the original task."
		agent.Tools = []string{}
	}
	return agent, req
}

func (r *Runner) RunTurn(ctx context.Context, req workflows.SessionRequest, emit func(workflows.ProviderEvent)) (result workflows.SessionResult, err error) {
	if req.Definition != nil && req.Definition.NativeEffortProfile != "" && (req.RepairOnly || req.Skill != nil) {
		return result, fmt.Errorf("native high effort cannot repair or invoke supplied skills")
	}
	if req.RepairOnly && req.Skill != nil {
		return workflows.SessionResult{}, fmt.Errorf("selected skill formatting repair is not certified")
	}
	agent, ok := r.Config.Agents[req.AgentID]
	if !ok {
		return workflows.SessionResult{}, fmt.Errorf("unknown agent %s", req.AgentID)
	}
	if req.RepairOnly && agent.Provider == "claude-sdk" && req.Definition != nil && req.Definition.ReasoningEffort != "" {
		return result, fmt.Errorf("native high effort cannot repair")
	}
	agent, req = isolateRepairTurn(agent, req)

	if req.Definition != nil {
		if req.AgentID != r.NativeTaskRole() {
			return workflows.SessionResult{}, fmt.Errorf("native task runtime role binding changed")
		}
		admitted, err := r.AdmitNativeTask(req.Definition)
		if err != nil {
			return workflows.SessionResult{}, err
		}
		if req.Definition.NativeEffortProfile != "" || admitted.NativeEffortProfile != "" {
			if !reflect.DeepEqual(admitted, req.Definition) || req.Model != "" && req.Model != admitted.Model || req.Output != nil && req.Output.RepairAttempts > 0 {
				return result, fmt.Errorf("native high effort requires its original admitted controls")
			}
		}
		if req.Definition.ToolPolicy != "" {
			if !reflect.DeepEqual(admitted, req.Definition) || req.Skill != nil || req.Output != nil && req.Output.RepairAttempts > 0 {
				return workflows.SessionResult{}, fmt.Errorf("native read-only task requires its original admitted policy, no skills, and repair-attempts: 0")
			}
			agent.Tools = append([]string{}, admitted.NativePolicy.NativeTools...)
			// Even role-granted broker tools are outside this task's ceiling.
			if req.Tools != nil {
				leaseOnly := *req.Tools
				leaseOnly.Binding = nil
				req.Tools = &leaseOnly
			}
		}
		agent.InstructionText += "\n\n" + req.Definition.DeveloperInstructions
		if req.Definition.Model != "" {
			agent.Model = req.Definition.Model
		}
	}
	// An admitted native policy removes broker authority before this check.
	if req.Skill == nil && agent.Provider == "claude-sdk" && len(agent.Tools) > 0 && req.Tools != nil && req.Tools.Binding != nil && len(req.Tools.Binding.Catalog()) > 0 {
		return workflows.SessionResult{}, fmt.Errorf("SDK direct native tools with managed broker lease release are not certified")
	}
	if req.Skill != nil {
		workspace := req.Workspace
		if workspace == "" {
			workspace = r.Workspace
		}
		if req.Skill.Workspace != "" && workspace != req.Skill.Workspace {
			return workflows.SessionResult{}, fmt.Errorf("selected-skill workspace changed after admission")
		}
		admitted, err := r.AdmitSkillTask(req.Skill)
		if err != nil {
			return workflows.SessionResult{}, err
		}
		if !reflect.DeepEqual(req.Skill, admitted) {
			return workflows.SessionResult{}, fmt.Errorf("skill capability profile changed")
		}
		if req.Definition != nil && req.Definition.ReasoningEffort != req.Skill.Effort {
			return workflows.SessionResult{}, fmt.Errorf("skill reasoning-effort changed")
		}
		if req.Model != "" && req.Model != req.Skill.Model {
			return workflows.SessionResult{}, fmt.Errorf("skill model changed")
		}
		req.Model = req.Skill.Model
		if err := req.SkillEvidence.Continuation(req.Skill, req.SessionID); err != nil {
			return workflows.SessionResult{}, err
		}
	}
	if req.Input != nil {
		req.Prompt, err = workflows.AgentTaskPrompt(req.Prompt, req.Input)
		if err != nil {
			return workflows.SessionResult{}, err
		}
	}
	agent.Execution.runID = req.RunID
	agent.Execution.invocationID = req.InvocationID
	agent.Execution.ownerRoot = r.Workspace
	turn, cancel, contextErr := turnContext(ctx, agent)
	if contextErr != nil {
		return workflows.SessionResult{}, contextErr
	}
	defer cancel()
	ctx = turn
	var observationErr error
	defer func() { err = errors.Join(err, observationErr) }()
	parentEmit := emit
	emit = func(event workflows.ProviderEvent) {
		if event.Type == "usage" && req.ObserveUsage != nil {
			usage, _ := event.Data["usage"].(map[string]any)
			key, _ := event.Data["observation_key"].(string)
			provider, model := r.UsageProvider(req.AgentID, req.Model)
			if recordErr := req.ObserveUsage(workflows.UsageUpdate{Key: key, Provider: provider, Model: model, SessionID: event.SessionID, Usage: usage, Incomplete: true}); recordErr != nil {
				observationErr = errors.Join(observationErr, recordErr)
				cancel()
			}
		}
		if parentEmit != nil {
			parentEmit(event)
		}
	}
	if agent.Provider == "codex-app-server" {
		result, err := r.codexTurn(ctx, agent, req, emit)
		if err != nil {
			return result, err
		}
		return limitResult(result, agent)
	}
	if agent.Provider != "claude-sdk" {
		if req.SessionID != "" {
			return workflows.SessionResult{}, fmt.Errorf("CLI compatibility adapter cannot resume provider sessions")
		}
		outputs, err := r.RunAgent(ctx, req.AgentRequest)
		status := workflows.RunStatusSucceeded
		if err != nil {
			status = workflows.RunStatusFailed
		}
		return workflows.SessionResult{Status: status, Outputs: outputs}, err
	}
	workspace := r.Workspace
	if agent.Workspace != "" {
		workspace = agent.Workspace
	}
	if req.Workspace != "" {
		workspace = req.Workspace
	}
	providerEnv, err := claudeSDKEnvironment(agent.Authentication)
	if err != nil {
		return workflows.SessionResult{}, err
	}
	model := agent.Model
	if req.Model != "" {
		model = req.Model
	}
	// A nil map is JSON null and does not grant the bridge formatter.
	var schema map[string]any
	if req.Output != nil {
		schema = req.Output.Schema
	}
	input := map[string]any{"managed_broker": (req.Definition == nil || req.Definition.NativePolicy == nil) && req.Skill == nil && len(agent.Tools) == 0 && (req.ObserveUsage != nil || req.Tools != nil && req.Tools.Binding != nil), "session_id": req.SessionID, "prompt": req.Prompt, "workspace": workspace, "model": model, "instructions": agent.InstructionText, "tools": agent.Tools, "repair_only": req.RepairOnly, "schema": schema}
	if req.Definition != nil && req.Definition.NativeEffortProfile != "" {
		input["native_effort"] = map[string]any{"profile": req.Definition.NativeEffortProfile, "model": req.Definition.Model, "requested": "high"}
	}
	var taskPolicy *workflows.NativeTaskPolicy
	if req.Definition != nil && req.Definition.NativePolicy != nil {
		taskPolicy = req.Definition.NativePolicy
		input["task_policy"] = taskPolicy
	}
	policyVerified := false
	defer func() {
		if taskPolicy == nil {
			return
		}
		if !policyVerified || result.SessionID == "" {
			err = errors.Join(err, fmt.Errorf("native task read-only initialization evidence is missing"))
			return
		}
		result.TaskPolicy = &workflows.NativeTaskPolicyEvidence{NativeRole: req.AgentID, Grant: *taskPolicy, Agent: req.ParentWorkerID, InvocationID: req.InvocationID, SessionFingerprint: workflows.NativeTaskSessionFingerprint(result.SessionID), FormattingTool: schema != nil}
	}()
	policyEmit := emit
	emit = func(event workflows.ProviderEvent) {
		if event.Type == "progress" && event.Data["type"] == "native_task_policy" {
			encoded, encodeErr := json.Marshal(event.Data["policy"])
			var observed workflows.NativeTaskPolicy
			if encodeErr != nil || json.Unmarshal(encoded, &observed) != nil || !reflect.DeepEqual(taskPolicy, &observed) || event.Data["formatting_tool"] != (schema != nil) {
				observationErr = errors.Join(observationErr, fmt.Errorf("native task read-only initialization changed"))
				cancel()
			} else {
				policyVerified = true
			}
		}
		if policyEmit != nil {
			policyEmit(event)
		}
	}
	if agent.Execution.Mode == "container" {
		input["workspace"] = "/workspace"
	}
	if req.Tools != nil && req.Tools.Binding != nil && !req.RepairOnly {
		catalog := []map[string]any{}
		for _, d := range req.Tools.Binding.Catalog() {
			catalog = append(catalog, map[string]any{"server": d.Server, "name": d.Name, "description": d.Description, "input_schema": d.InputSchema, "wire_name": workflows.ToolWireName(d), "controller_validation": d.ControllerValidation})
		}
		input["broker_tools"] = catalog
	}
	if req.Skill != nil {
		skill, err := skillBridgeInput(req)
		if err != nil {
			return workflows.SessionResult{}, err
		}
		input["skill"] = skill
		input["tools"] = append(append([]string(nil), agent.Tools...), "Skill")
		if len(req.Skill.Children) != 0 {
			input["tools"] = append(input["tools"].([]string), "Agent")
		}
	}
	command := agent.Command
	if command == "" {
		command = "node"
	}
	cmd := exec.CommandContext(ctx, command, agent.Bridge)
	cmd.Dir = workspace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return workflows.SessionResult{}, err
	}
	defer stdin.Close()
	writer := &bridgeWriter{writer: stdin}
	// Authentication is explicit. The SDK receives an engine-owned config directory;
	// host user/project settings and native role/skill/plugin discovery are disabled.
	state, err := providerStateDir(r.Workspace, "claude", req)
	if err != nil {
		return workflows.SessionResult{}, err
	}
	// The pinned CLI counts original StructuredOutput tool calls, not repairs.
	// Zero aborts after an ordinary tool result before formatting can begin;
	// one permits the original formatter. The bridge's Stop hook prevents
	// implicit continuations, leaving repairs to the engine.
	cmd.Env = append(providerEnv, "CLAUDE_CONFIG_DIR="+state, "HOME="+filepath.Join(state, "home"), "MAX_STRUCTURED_OUTPUT_RETRIES=1", "ENABLE_CLAUDEAI_MCP_SERVERS=false")
	var stderr boundedBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return workflows.SessionResult{}, err
	}
	cleanup, err := superviseContainer(ctx, cmd, agent, workspace, state, true)
	if err != nil {
		return workflows.SessionResult{}, err
	}
	defer cleanup()
	// Capture termination before replacing Cancel. Async interruption and bridge
	// recovery must not run durable cleanup concurrently with the sole Wait.
	guardianCancel := cmd.Cancel
	if guardianCancel == nil {
		return workflows.SessionResult{}, fmt.Errorf("supervisor cancellation is unavailable")
	}
	stop := newCancellationStop(func() { _ = guardianCancel() })
	defer stop.finish()
	// Cancellation first requests SDK interruption. The guardian remains the
	// five-second fallback and still observes controller owner loss directly.
	const sdkInterruptGrace = 5 * time.Second
	// os/exec starts WaitDelay when Cancel returns, before this protocol grace.
	// Retain the supervisor's cleanup budget after that grace instead of killing
	// the guardian at the same instant it first receives the shutdown request.
	if cmd.WaitDelay > 0 {
		cmd.WaitDelay += sdkInterruptGrace
	}
	cmd.Cancel = func() error {
		if stop.arm(sdkInterruptGrace) {
			go func() { _ = writer.send(map[string]any{"type": "interrupt"}) }()
		}
		return nil
	}
	if input["managed_broker"] == true && req.ObserveUsage != nil {
		if err = workflows.BeginManagedSDKInvocation(ctx, req.RunID, req.InvocationID, model); err != nil {
			return workflows.SessionResult{}, err
		}
	}
	if err = cmd.Start(); err != nil {
		return workflows.SessionResult{}, err
	}

	invocationTools := req.Tools
	if req.RepairOnly {
		invocationTools = nil
	}
	if input["managed_broker"] == true && req.ObserveUsage != nil {
		ctx = context.WithValue(ctx, sdkModelBindingKey{}, sdkModelBinding(func(requested, resolved string) error {
			return workflows.BindManagedSDKModel(ctx, req.RunID, req.InvocationID, requested, resolved)
		}))
	}
	result, parseErr := bridgeTurnControlled(ctx, stdout, writer, input, invocationTools, emit, stop.stop, req.AuthorizeSkillChild, func(proof sdkBrokerProof) error {
		if req.ObserveUsage != nil {
			if err := req.ObserveUsage(workflows.UsageUpdate{Key: "sdk-response:" + proof.ResponseID, Provider: "claude-sdk", Model: proof.Model, SessionID: proof.SessionID, Usage: proof.Usage, Incomplete: true}); err != nil {
				return err
			}
		}
		if req.ObserveUsage != nil {
			return workflows.CheckManagedSDKAuthority(ctx, req.RunID, req.InvocationID)
		}
		return ctx.Err()
	}, func() error {
		if req.ObserveUsage != nil {
			return workflows.CheckManagedSDKAuthority(ctx, req.RunID, req.InvocationID)
		}
		return ctx.Err()
	}, func(terminal workflows.SessionResult) error {
		if req.ObserveUsage == nil {
			return nil
		}
		if req.SessionID != "" && terminal.SessionID != req.SessionID {
			return fmt.Errorf("known SDK terminal changed original resumed session")
		}
		return workflows.RecordManagedSDKTerminalCost(ctx, req.RunID, req.InvocationID, terminal)
	})
	if req.Skill != nil && len(req.Skill.Children) != 0 && result.Outputs != nil {
		raw, _ := result.Outputs["native_child_result"].(map[string]any)
		if raw == nil {
			// Keep known parent partials without labeling them cumulative child
			// accounting. No original terminal means this turn remains on hold.
			result.Outputs["usage_incomplete"] = true
			parseErr = errors.Join(parseErr, fmt.Errorf("native child original accounting terminal is missing"))
		} else {
			update, usageErr := workflows.SkillChildUsage(raw)
			result.Outputs["native_parent_usage"] = raw["usage"]
			result.Outputs["native_model_usage"] = raw["modelUsage"]
			result.Outputs["usage"] = update.Usage
			result.Outputs["usage_counter_basis"] = update.CounterBasis
			result.Outputs["usage_incomplete"] = update.Incomplete || result.Outputs["native_attempt_error"] != nil
			result.Outputs["cost_usd"] = update.CostUSD
			result.Outputs["provider"] = update.Provider
			result.Outputs["model"] = update.Model
			result.Outputs["session_id"] = result.SessionID
			parseErr = errors.Join(parseErr, usageErr)
		}
	}
	if parseErr == nil && req.SessionID != "" && result.SessionID != req.SessionID {
		parseErr = fmt.Errorf("provider returned an unexpected resumed session identity")
	}
	if parseErr != nil {
		stop.stop()
	}
	stop.finish()
	waitErr := cmd.Wait()
	if cmd.ProcessState != nil && (cmd.ProcessState.ExitCode() == 125 || cmd.ProcessState.ExitCode() < 0) {
		cleanupErr := errors.Join(ctx.Err(), fmt.Errorf("%w: %v", process.ErrCleanup, waitErr))
		if req.Definition != nil && req.Definition.NativeEffortProfile != "" {
			cleanupErr = errors.Join(cleanupErr, parseErr)
		}
		return result, cleanupErr
	}
	if ctx.Err() != nil {
		if req.Definition != nil && req.Definition.NativeEffortProfile != "" {
			return result, errors.Join(ctx.Err(), parseErr)
		}
		return result, ctx.Err()
	}
	if parseErr != nil {
		return result, parseErr
	}
	if waitErr != nil {
		return result, fmt.Errorf("Claude SDK bridge: %w", waitErr)
	}
	if stderr.overflow {
		return result, fmt.Errorf("bridge diagnostics exceed limit")
	}
	if result.Status != workflows.RunStatusSucceeded {
		return result, fmt.Errorf("provider terminal status %s", result.Status)
	}
	if result.Outputs != nil {
		result.Outputs["provider"] = agent.Provider
		result.Outputs["provider_status"] = result.ProviderStatus
		result.Outputs["provider_version"] = result.ProviderVersion
		result.Outputs["session_id"] = result.SessionID
	}
	if err = nativeEffortReceipt(req, &result); err != nil {
		return result, err
	}
	result, err = limitResult(result, agent)
	if err == nil && input["managed_broker"] == true && req.ObserveUsage != nil {
		err = workflows.CheckpointManagedSDKTerminal(ctx, result)
	}
	return result, err
}

// Only explicit provider authentication is added by each session adapter.
// In particular GH_TOKEN, SSH_AUTH_SOCK and host tool configuration are excluded.
func providerEnvironment(extra string) []string {
	keys := []string{"PATH", "LANG", "LC_ALL", "TMPDIR", "SYSTEMROOT"}
	if extra != "" {
		keys = append(keys, extra)
	}
	out := []string{}
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func stripJSONText(s string) string { return strings.TrimSpace(s) }

func (r *Runner) SecretValues() map[string]string {
	out := map[string]string{}
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY"} {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			out[key] = value
		}
	}
	for id, agent := range r.Config.Agents {
		if ref := agent.Authentication.CredentialEnv; ref != "" {
			if v, ok := os.LookupEnv(ref); ok {
				out["provider_"+id] = v
			}
		}
	}
	for id, agent := range r.Config.Agents {
		if agent.Provider == "codex-app-server" && agent.Authentication.Mode == "native" {
			if login, err := nativeCodexCredentials(agent); err == nil {
				for key, value := range login {
					if key != "type" {
						if value, ok := value.(string); ok {
							out["native_"+id+"_"+key] = value
						}
					}
				}
			}
		}
	}
	for name, server := range r.Config.MCPServers {
		for key, ref := range server.Environment {
			if value, ok := os.LookupEnv(ref); ok {
				out[fmt.Sprintf("mcp:%q:environment:%q", name, key)] = value
			}
		}
		for key, ref := range server.Headers {
			if value, ok := os.LookupEnv(ref); ok {
				out[fmt.Sprintf("mcp:%q:header:%q", name, key)] = value
			}
		}
	}
	return out
}

func (r *Runner) WorkerLimits(id string) (workflows.WorkerLimits, error) {
	a, ok := r.Config.Agents[id]
	if !ok {
		return workflows.WorkerLimits{}, fmt.Errorf("unknown role %s", id)
	}
	limit := a.Limits
	var duration time.Duration
	var err error
	if limit.TurnTimeout != "" {
		duration, err = time.ParseDuration(limit.TurnTimeout)
		if err != nil {
			return workflows.WorkerLimits{}, err
		}
	}
	return workflows.WorkerLimits{MaxWorkers: limit.MaxWorkers, MaxDepth: limit.MaxDepth, MaxQueued: limit.MaxQueued, MaxTurns: limit.MaxTurns, TurnDuration: duration, MaxOutput: limit.MaxOutput}, nil
}

// Compatibility subprocesses receive only their own provider credential route.
func nativeProviderEnvironment(agent Agent) []string {
	out := providerEnvironment(agent.Authentication.CredentialEnv)
	keys := []string{"HOME", "USER", "LOGNAME", "SHELL", "TERM", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"}
	if agent.Provider == "claude" || agent.Provider == "claude-cli" {
		keys = append(keys, "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL")
	} else {
		keys = append(keys, "CODEX_HOME", "OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL")
	}
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+value)
		}
	}
	return out
}

func (r *Runner) WorkerAccess(id string) (workflows.WorkerAccess, error) {
	a, ok := r.Config.Agents[id]
	if !ok {
		return workflows.WorkerAccess{}, fmt.Errorf("unknown role")
	}
	workspace := r.Workspace
	if a.Workspace != "" {
		workspace = a.Workspace
	}
	absolute, err := filepath.Abs(workspace)
	if err != nil {
		return workflows.WorkerAccess{}, err
	}
	real, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return workflows.WorkerAccess{}, err
	}
	access := workflows.WorkerAccess{Container: a.Execution.Mode == "container", Writable: true, Workspace: real}
	access.Cleanup = "process-group"
	if access.Container || runtime.GOOS == "linux" {
		access.Cleanup = "strict"
	}
	if a.Provider == "codex-app-server" && (a.Sandbox == "" || a.Sandbox == "read-only") {
		access.Writable = false
	}
	if access.Container {
		access.Writable = a.Execution.Writable
	}
	return access, nil
}

// workerWorkspaceWithinScope is the lexical scope rule applied after runtime
// realpath resolution. Inspection shares this rule without claiming that the
// supplied paths exist or that symlinks preserve their lexical relationship.
func workerWorkspaceWithinScope(scope, target string) bool {
	rel, err := filepath.Rel(scope, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (r *Runner) WithWorkerWorkspace(role, workspace string) (workflows.SessionRunner, error) {
	access, err := r.WorkerAccess(role)
	if err != nil {
		return nil, err
	}
	target, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil, err
	}
	if !workerWorkspaceWithinScope(access.Workspace, target) {
		return nil, fmt.Errorf("child workspace exceeds role workspace scope")
	}
	cfg := r.Config
	cfg.Agents = make(map[string]Agent, len(r.Config.Agents))
	for id, a := range r.Config.Agents {
		cfg.Agents[id] = a
	}
	a := cfg.Agents[role]
	a.Workspace = target
	cfg.Agents[role] = a
	return &Runner{Config: cfg, Workspace: r.Workspace}, nil
}

// NativeTaskRole returns the selector from this runner's admitted configuration.
func (r *Runner) NativeTaskRole() string { return r.Config.NativeRole() }

func (r *Runner) nativeTaskRuntime() (Agent, error) {
	return nativeTaskRole(r.Config, r.NativeTaskRole())
}

func nativeTaskRole(cfg Config, id string) (Agent, error) {
	role, _, err := checkNativeTaskRole(cfg, id)
	return role, err
}

func checkNativeTaskRole(cfg Config, id string) (Agent, string, error) {
	role, ok := cfg.Agents[id]
	if !ok {
		return Agent{}, "unconfigured_native_role", fmt.Errorf("agent/run references unconfigured runtime role %q", id)
	}
	if role.Provider != "codex-app-server" && role.Provider != "claude-sdk" {
		return Agent{}, "unsupported_native_provider", fmt.Errorf("agent/run requires runtime provider codex-app-server or claude-sdk")
	}
	if role.Provider == "codex-app-server" {
		if role.ManagedBuild != nil {
			if err := validateManagedBuildRole(role); err != nil {
				return Agent{}, "invalid_managed_build_role", err
			}
		} else if role.Tools != nil || len(role.MCPGrants) > 0 {
			return Agent{}, "uncertified_codex_tool_subset", fmt.Errorf("Codex managed tool subsets are not certified")
		}
	}
	return role, "", nil
}

// AdmitNativeTask resolves behavior against the admitted runtime. It does
// not add managed tools, repair support, authentication or execution authority.
func (r *Runner) AdmitNativeTask(definition *workflows.AgentDefinition) (*workflows.AgentDefinition, error) {
	role, err := r.nativeTaskRuntime()
	if err != nil {
		return nil, err
	}
	if err := validateNativeTaskDefinition(role, definition); err != nil {
		return nil, err
	}
	if err := verifyNativePolicyPrerequisites(role, definition); err != nil {
		return nil, err
	}
	return admitNativeTaskControls(role, definition)
}

func validateNativeTaskDefinition(role Agent, definition *workflows.AgentDefinition) error {
	_, err := nativeEffortProfile(role, definition)
	return err
}

// admitNativeTaskControls shares definition/model/grant resolution without
// inspecting runtime files, credentials or the current workspace.
func admitNativeTaskControls(role Agent, definition *workflows.AgentDefinition) (*workflows.AgentDefinition, error) {
	if err := validateNativeTaskDefinition(role, definition); err != nil {
		return nil, err
	}
	result := *definition
	var err error
	result.NativeEffortProfile, err = nativeEffortProfile(role, definition)
	if err != nil {
		return nil, err
	}
	result.NativePolicy, err = admitNativePolicyControls(role, definition)
	if err != nil {
		return nil, err
	}
	if result.Model == "" {
		result.Model = role.Model
	}
	return &result, nil
}

// AdmitNativeOutput checks the selected runtime even when a new task has no
// output contract. Recovery retains its original admission policy below.
func (r *Runner) AdmitNativeOutput(contract *workflows.AgentOutputContract) error {
	role, err := r.nativeTaskRuntime()
	if err != nil {
		return err
	}
	return admitNativeOutputControls(r.NativeTaskRole(), role, contract)
}

func admitNativeOutputControls(id string, role Agent, contract *workflows.AgentOutputContract) error {
	if contract == nil {
		return nil
	}
	if role.Provider == "codex-app-server" && role.ManagedBuild == nil && contract.RepairAttempts > 0 {
		return fmt.Errorf("Codex tool-free output repair is not certified; set repair-attempts: 0")
	}
	return validateConversationOutput(id, role, contract.Schema)
}

// ValidateNativeOutput applies the policy retained at fresh admission after
// expressions have been rendered. Historical Roles carry no policy marker.
func (r *Runner) ValidateNativeOutput(contract *workflows.AgentOutputContract) error {
	if err := r.validateNativeAdmissionProfile(); err != nil {
		return err
	}
	if r.Config.NativeTaskAdmission == 0 {
		return nil
	}
	if r.Config.NativeTaskAdmission != 1 && r.Config.NativeTaskAdmission != 2 {
		return fmt.Errorf("unsupported native output admission policy")
	}
	return r.AdmitNativeOutput(contract)
}

// ValidateNativeModel preserves historical expression fallback while rejecting
// incompatible rendered models before the first dispatch of a new admission.
func (r *Runner) ValidateNativeModel(model any) error {
	if err := r.validateNativeAdmissionProfile(); err != nil {
		return err
	}
	if r.Config.NativeTaskAdmission == 0 {
		return nil
	}
	if r.Config.NativeTaskAdmission != 1 && r.Config.NativeTaskAdmission != 2 {
		return fmt.Errorf("unsupported native task admission policy")
	}
	if model != nil {
		if _, ok := model.(string); !ok {
			return fmt.Errorf("agent model must be a string")
		}
	}
	return nil
}

func (r *Runner) validateNativeAdmissionProfile() error {
	role := r.Config.Agents[r.NativeTaskRole()]
	if r.Config.NativeTaskAdmission == 2 {
		if role.ManagedBuild == nil {
			return fmt.Errorf("managed admission requires its original managed build")
		}
		return validateManagedBuildRole(role)
	}
	if role.ManagedBuild != nil {
		return fmt.Errorf("historical native admission cannot acquire managed build authority")
	}
	return nil
}

// Conversation tools always use the engine broker. Selected native skills
// have their separate retained surface and do not enter this contract.
func (r *Runner) ValidateConversationRole(id string) error {
	a, ok := r.Config.Agents[id]
	if !ok {
		return fmt.Errorf("unknown conversation agent %s", id)
	}
	if a.Provider == "claude-sdk" && len(a.Tools) > 0 {
		return fmt.Errorf("conversation role %s: direct native tools with broker lease release are not certified", id)
	}
	return nil
}
