package clirunner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type sdkModelBindingKey struct{}
type sdkModelBinding func(requested, resolved string) error

type bridgeWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (w *bridgeWriter) send(value map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	value["version"] = 2
	return json.NewEncoder(w.writer).Encode(value)
}

type bridgeFrame struct {
	Version         int             `json:"version"`
	Type            string          `json:"type"`
	SessionID       string          `json:"session_id"`
	Status          string          `json:"status"`
	ProviderStatus  string          `json:"provider_status"`
	ProviderVersion string          `json:"provider_version"`
	Outputs         map[string]any  `json:"outputs"`
	ErrorClass      string          `json:"error_class"`
	Error           string          `json:"error"`
	Data            map[string]any  `json:"data"`
	CallID          string          `json:"call_id"`
	CallIDs         []string        `json:"call_ids"`
	Server          string          `json:"server"`
	Tool            string          `json:"tool"`
	Arguments       json.RawMessage `json:"arguments"`
}

// bridgeTurn has exactly one reader. Broker calls run independently, while the
// adapter's blocked barrier serializes suspension with result delivery.
func bridgeTurn(ctx context.Context, reader io.Reader, writer *bridgeWriter, input map[string]any, tools *workflows.InvocationTools, emit func(workflows.ProviderEvent), stop func(), authorizeChild ...func(context.Context, workflows.SkillChildObservation) error) (workflows.SessionResult, error) {
	var child func(context.Context, workflows.SkillChildObservation) error
	if len(authorizeChild) == 1 {
		child = authorizeChild[0]
	}
	return bridgeTurnControlled(ctx, reader, writer, input, tools, emit, stop, child, nil, nil)
}

func bridgeTurnControlled(ctx context.Context, reader io.Reader, writer *bridgeWriter, input map[string]any, tools *workflows.InvocationTools, emit func(workflows.ProviderEvent), stop func(), authorizeChild func(context.Context, workflows.SkillChildObservation) error, observe func(sdkBrokerProof) error, authority func() error, knownTerminal ...func(workflows.SessionResult) error) (workflows.SessionResult, error) {
	parentCtx := ctx
	ctx, cancel := context.WithCancel(ctx)
	var callbacks sync.WaitGroup
	defer func() { cancel(); stop(); callbacks.Wait() }()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxOutput)
	var managed *sdkBrokerBatch
	if input["managed_broker"] == true {
		managed = newSDKBrokerBatch(tools, observe, authority)
	}
	effort, high := input["native_effort"].(map[string]any)
	if input["native_effort"] != nil && (!high || len(effort) != 3 || effort["profile"] != workflows.ClaudeNativeHighProfile || effort["model"] != workflows.ClaudeNativeHighModel || effort["requested"] != "high") {
		return workflows.SessionResult{}, fmt.Errorf("%w: invalid expected native effort", workflows.ErrActionIntegrity)
	}
	effortReady, effortStop, effortTerminal := false, false, false
	expectedSession, _ := input["session_id"].(string)
	if high && (len(expectedSession) > 256 || input["session_id"] != nil && input["session_id"] != expectedSession || input["model"] != workflows.ClaudeNativeHighModel) {
		return workflows.SessionResult{}, fmt.Errorf("%w: invalid native effort requested model/session", workflows.ErrActionIntegrity)
	}
	var result workflows.SessionResult
	var stateMu sync.Mutex
	pending := map[string]string{}
	nativeWork := map[string]bool{}
	known := map[string]string{}
	failures := make(chan error, 1)
	report := func(err error) {
		select {
		case failures <- err:
		default:
		}
		cancel()
		if parentCtx.Err() == nil {
			stop()
		}
	}
	var negotiated atomic.Bool
	negotiationTimer := time.AfterFunc(5*time.Second, func() {
		if !negotiated.Load() {
			report(fmt.Errorf("bridge protocol negotiation timed out before turn effects"))
		}
	})
	defer negotiationTimer.Stop()
	started := false
	var modelObservation map[string]any
	terminal := false
	total := 0
	for scanner.Scan() {
		total += len(scanner.Bytes())
		if total > maxOutput {
			return result, fmt.Errorf("bridge stream exceeds limit")
		}
		var frame bridgeFrame
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			return result, fmt.Errorf("invalid bridge frame: %w", err)
		}
		if frame.Version != BridgeProtocolVersion {
			return result, fmt.Errorf("unsupported bridge protocol version %d; protocol 2 required", frame.Version)
		}
		if terminal {
			return result, fmt.Errorf("bridge emitted data after terminal status")
		}
		if !started {
			if frame.Type != "hello" {
				return result, fmt.Errorf("bridge must negotiate before turn effects")
			}
			if frame.ProviderVersion != "claude-agent-sdk@"+ClaudeSDKVersion {
				return result, fmt.Errorf("bridge provider dependency mismatch before turn effects")
			}
			result.ProviderVersion = frame.ProviderVersion
			if emit != nil {
				emit(workflows.ProviderEvent{Type: "provider_identity", Data: map[string]any{"provider": "claude-sdk", "provider_version": frame.ProviderVersion}})
			}
			negotiated.Store(true)
			negotiationTimer.Stop()
			input["type"] = "turn_start"
			if err := writer.send(input); err != nil {
				return result, err
			}
			started = true
			continue
		}
		if high && len(frame.SessionID) > 256 {
			return result, fmt.Errorf("%w: native effort session exceeds bound", workflows.ErrActionIntegrity)
		}
		if frame.Type == "provider_model_observation" && (result.SessionID == "" || frame.SessionID != result.SessionID || expectedSession != "" && frame.SessionID != expectedSession) {
			return result, fmt.Errorf("provider model observation lacks original session identity")
		}
		if frame.SessionID != "" {
			if high && expectedSession != "" && frame.SessionID != expectedSession {
				return result, fmt.Errorf("%w: native effort replaced requested session", workflows.ErrActionIntegrity)
			}
			if result.SessionID != "" && frame.SessionID != result.SessionID {
				if high {
					return result, fmt.Errorf("%w: native effort session identity changed", workflows.ErrActionIntegrity)
				}
				return result, fmt.Errorf("bridge changed session identity within a turn")
			}
			result.SessionID = frame.SessionID
		}
		if high && (!effortReady || effortStop || effortTerminal) && (frame.Type == "tool_request" || frame.Type == "native_request" || frame.Type == "broker_model_start") {
			return result, fmt.Errorf("%w: native effort was not bound before effects", workflows.ErrActionIntegrity)
		}
		if high && (frame.Type == "native_request" || frame.Type == "tool_request") && (frame.SessionID == "" || result.SessionID == "") {
			return result, fmt.Errorf("%w: native effort effect lacks original session", workflows.ErrActionIntegrity)
		}
		switch frame.Type {
		case "provider_model_observation":
			if modelObservation != nil || result.ProviderVersion != "claude-agent-sdk@"+ClaudeSDKVersion || len(scanner.Bytes()) > 2048 || len(frame.Data) != 6 || frame.Data["version"] != float64(1) || frame.Data["provider"] != "claude-sdk" || frame.Data["scope"] != "last_parent_response" || frame.Data["source"] != "sdk.assistant.message.model" {
				return result, fmt.Errorf("invalid provider model observation")
			}
			var envelope map[string]json.RawMessage
			if json.Unmarshal(scanner.Bytes(), &envelope) != nil || len(envelope) != 4 {
				return result, fmt.Errorf("provider model observation envelope changed")
			}
			model, modelOK := frame.Data["model"].(string)
			response, responseOK := frame.Data["response_id"].(string)
			if !modelOK || !responseOK || !providerModelLiteral(model, 512) || !providerModelLiteral(response, 256) || !providerModelLiteral(frame.SessionID, 256) {
				return result, fmt.Errorf("invalid provider model observation literal")
			}
			modelObservation = map[string]any{"version": 1, "provider": "claude-sdk", "scope": "last_parent_response", "source": "sdk.assistant.message.model", "model": model, "response_id": response, "session_id": frame.SessionID, "provider_version": result.ProviderVersion}
			if raw, err := json.Marshal(modelObservation); err != nil || len(raw) > 2048 {
				return result, fmt.Errorf("provider model observation exceeds bound")
			}
		case "native_effort_ready", "native_effort_stop":
			if !high || len(frame.Data) != 4 || frame.Data["profile"] != effort["profile"] || frame.Data["model"] != effort["model"] || frame.Data["requested"] != "high" || frame.Data["applied"] != "high" {
				return result, fmt.Errorf("%w: native effort observation changed", workflows.ErrActionIntegrity)
			}
			if frame.Type == "native_effort_ready" {
				if effortReady || frame.SessionID != "" {
					return result, fmt.Errorf("%w: duplicate native effort readiness", workflows.ErrActionIntegrity)
				}
				effortReady = true
				if err := writer.send(map[string]any{"type": "native_effort_bound", "profile": effort["profile"], "model": effort["model"], "applied": "high"}); err != nil {
					return result, err
				}
			} else {
				if !effortReady || effortStop || effortTerminal || frame.SessionID == "" {
					return result, fmt.Errorf("%w: invalid native effort Stop", workflows.ErrActionIntegrity)
				}
				effortStop = true
			}
		case "native_effort_terminal":
			// This bounded original-terminal observation conveys accounting only.
			// It cannot issue an effort receipt or settle/reopen the invocation.
			if !high || !effortReady || effortTerminal || input["model"] != workflows.ClaudeNativeHighModel || frame.SessionID == "" || len(frame.Data) < 3 || len(frame.Data) > 4 || frame.Data["model"] != workflows.ClaudeNativeHighModel || frame.Data["provider_status"] != "success" {
				return result, fmt.Errorf("%w: invalid native effort terminal observation", workflows.ErrActionIntegrity)
			}
			for key := range frame.Data {
				if key != "model" && key != "provider_status" && key != "usage" && key != "cost_usd" {
					return result, fmt.Errorf("%w: unknown native effort accounting field", workflows.ErrActionIntegrity)
				}
			}
			usage, ok := frame.Data["usage"].(map[string]any)
			if !ok || len(usage) > 4 {
				return result, fmt.Errorf("%w: invalid native effort usage", workflows.ErrActionIntegrity)
			}
			for key, raw := range usage {
				if key != "input_tokens" && key != "output_tokens" && key != "cache_read_input_tokens" && key != "cache_creation_input_tokens" {
					return result, fmt.Errorf("%w: invalid native effort counter", workflows.ErrActionIntegrity)
				}
				value, ok := raw.(float64)
				if !ok || value < 0 || value > 9007199254740991 || math.Trunc(value) != value {
					return result, fmt.Errorf("%w: invalid native effort counter", workflows.ErrActionIntegrity)
				}
			}
			outputs := map[string]any{"usage": usage}
			if raw, exists := frame.Data["cost_usd"]; exists {
				value, ok := raw.(float64)
				if !ok || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
					return result, fmt.Errorf("%w: invalid native effort cost", workflows.ErrActionIntegrity)
				}
				outputs["cost_usd"] = value
			}
			if managed != nil {
				if err := managed.complete(outputs); err != nil {
					return result, fmt.Errorf("%w: %v", workflows.ErrActionIntegrity, err)
				}
				if len(knownTerminal) == 1 {
					accounting := workflows.SessionResult{Status: workflows.RunStatusSucceeded, SessionID: frame.SessionID, ProviderStatus: "success", ProviderVersion: result.ProviderVersion, Outputs: outputs}
					if err := knownTerminal[0](accounting); err != nil {
						return result, err
					}
				}
			}
			effortTerminal = true
			result.Outputs = outputs
		case "hello":
			return result, fmt.Errorf("duplicate bridge negotiation")
		case "broker_model_identity":
			requested, _ := input["model"].(string)
			got, _ := frame.Data["requested"].(string)
			resolved, _ := frame.Data["resolved"].(string)
			if managed == nil || input["model_bound"] == true || got != requested || resolved == "" || len(resolved) > 256 {
				return result, fmt.Errorf("invalid SDK initialization model identity")
			}
			if bind, ok := ctx.Value(sdkModelBindingKey{}).(sdkModelBinding); ok {
				if err := bind(requested, resolved); err != nil {
					return result, err
				}
			}
			input["model"], input["model_bound"] = resolved, true
			if err := writer.send(map[string]any{"type": "model_bound", "model": resolved}); err != nil {
				return result, err
			}
		case "broker_model_start":
			_, bindingRequired := ctx.Value(sdkModelBindingKey{}).(sdkModelBinding)
			if managed == nil || bindingRequired && input["model_bound"] != true {
				return result, fmt.Errorf("unadmitted SDK model start")
			}
			if err := managed.start(frame.Data); err != nil {
				return result, err
			}
		case "broker_batch":
			if managed == nil {
				return result, fmt.Errorf("unadmitted SDK response proof")
			}
			model, _ := input["model"].(string)
			if err := managed.seal(ctx, frame.Data, model, frame.SessionID); err != nil {
				return result, err
			}
		case "broker_attempt_uncertainty":
			result.Status = workflows.RunStatusFailed
			if result.Outputs == nil {
				result.Outputs = map[string]any{}
			}
			// The aggregate bridge stream limit also bounds this original diagnostic.
			evidence := frame.Data["raw"]
			result.Outputs["native_attempt_error"] = evidence
			result.Outputs["usage_incomplete"] = true
			if raw, ok := evidence.(map[string]any); ok {
				result.ProviderStatus, _ = raw["subtype"].(string)
				if result.ProviderStatus == "" {
					result.ProviderStatus, _ = raw["error"].(string)
				}
				if result.ProviderStatus == "" {
					result.ProviderStatus, _ = raw["type"].(string)
				}
			}
			diagnostic, _ := json.Marshal(evidence)
			return result, errors.Join(fmt.Errorf("provider failed: %s", diagnostic), fmt.Errorf("original SDK model attempt is uncertain"))
		case "native_request":
			if managed != nil {
				return result, fmt.Errorf("native work outside managed broker profile")
			}
			allowed := false
			if native, ok := input["tools"].([]string); ok {
				for _, name := range native {
					if frame.Tool == name {
						allowed = true
						break
					}
				}
			}
			if frame.Tool == "StructuredOutput" && input["schema"] != nil {
				allowed = true
			}
			if !allowed || frame.CallID == "" || len(frame.CallID) > 256 {
				return result, fmt.Errorf("unconfigured native tool permission request")
			}
			if frame.Tool == "Agent" {
				var observation workflows.SkillChildObservation
				raw, err := json.Marshal(frame.Data)
				if err != nil || json.Unmarshal(raw, &observation) != nil || observation.ParentCallID != frame.CallID || observation.Kind != "permit" || authorizeChild == nil {
					return result, fmt.Errorf("native child lacks original durable authorization")
				}
				if err = authorizeChild(ctx, observation); err != nil {
					return result, err
				}
			}
			stateMu.Lock()
			if len(nativeWork) >= 128 {
				stateMu.Unlock()
				return result, fmt.Errorf("native tool concurrency exceeds 128")
			}
			if nativeWork[frame.CallID] {
				stateMu.Unlock()
				return result, fmt.Errorf("duplicate native work identity")
			}
			nativeWork[frame.CallID] = true
			stateMu.Unlock()
			callbacks.Add(1)
			go func(id string) {
				defer callbacks.Done()
				stateMu.Lock()
				defer stateMu.Unlock()
				if tools != nil && tools.Lease != nil {
					if err := tools.Lease.Reacquire(ctx); err != nil {
						report(err)
						return
					}
				}
				if err := writer.send(map[string]any{"type": "native_permit", "call_id": id}); err != nil {
					report(err)
				}
			}(frame.CallID)
		case "native_complete":
			stateMu.Lock()
			if !nativeWork[frame.CallID] {
				stateMu.Unlock()
				return result, fmt.Errorf("unknown native work completion")
			}
			delete(nativeWork, frame.CallID)
			stateMu.Unlock()
		case "tool_request":
			if tools == nil || tools.Binding == nil || tools.Lease == nil {
				return result, fmt.Errorf("provider requested unconfigured broker tool")
			}
			if frame.CallID == "" || len(frame.CallID) > 256 {
				return result, fmt.Errorf("invalid bridge tool call identity")
			}
			request := workflows.ToolRequest{CallID: frame.CallID, Server: frame.Server, Tool: frame.Tool, Arguments: frame.Arguments}
			if managed != nil {
				if err := managed.queue(request); err != nil {
					return result, err
				}
				continue
			}
			identityBytes, _ := json.Marshal(request)
			identity := string(identityBytes)
			stateMu.Lock()
			if prior, ok := known[frame.CallID]; ok && prior != identity {
				stateMu.Unlock()
				return result, fmt.Errorf("bridge tool identity reused with conflicting content")
			}
			if _, ok := pending[frame.CallID]; ok {
				stateMu.Unlock()
				continue
			}
			if len(pending) >= 128 {
				stateMu.Unlock()
				return result, fmt.Errorf("bridge callback concurrency exceeds 128")
			}
			known[frame.CallID] = identity
			pending[frame.CallID] = identity
			stateMu.Unlock()
			callbacks.Add(1)
			go func(request workflows.ToolRequest) {
				defer callbacks.Done()
				value, err := tools.Binding.Call(ctx, request)
				if err != nil && !workflows.KnownToolDenial(ctx, tools.Binding, request, err) {
					report(err)
					return
				}
				stateMu.Lock()
				defer stateMu.Unlock()
				// Holding this lock prevents a later barrier from suspending the
				// lease between reacquisition and the result that resumes SDK work.
				if acquireErr := tools.Lease.Reacquire(ctx); acquireErr != nil {
					report(acquireErr)
					return
				}
				response := map[string]any{"type": "tool_result", "call_id": request.CallID}
				if err != nil {
					response["error"] = err.Error()
				} else {
					response["result"] = value
				}
				if writeErr := writer.send(response); writeErr != nil {
					report(writeErr)
					return
				}
				delete(pending, request.CallID)
			}(request)
		case "blocked":
			if managed != nil {
				if err := managed.blocked(ctx, frame, writer, &callbacks, report); err != nil {
					return result, err
				}
				continue
			}
			if tools == nil || tools.Lease == nil {
				return result, fmt.Errorf("unconfigured provider wait barrier")
			}
			stateMu.Lock()
			if len(nativeWork) > 0 {
				stateMu.Unlock()
				return result, fmt.Errorf("provider declared quiescence with native work still active")
			}
			ids := map[string]bool{}
			for _, id := range frame.CallIDs {
				if _, ok := known[id]; !ok {
					stateMu.Unlock()
					return result, fmt.Errorf("wait barrier names an unknown callback")
				}
				ids[id] = true
			}
			for id := range pending {
				if !ids[id] {
					stateMu.Unlock()
					return result, fmt.Errorf("provider wait barrier omitted runnable callback")
				}
			}
			if len(pending) > 0 {
				if err := tools.Lease.Suspend(); err != nil {
					stateMu.Unlock()
					return result, err
				}
			}
			stateMu.Unlock()
		case "result":
			var integrityErr error
			if frame.ErrorClass != "" {
				if !high || frame.Status != workflows.RunStatusFailed || (frame.ErrorClass != "action_integrity" && frame.ErrorClass != "authentication") {
					return result, fmt.Errorf("%w: invalid bridge failure classification", workflows.ErrActionIntegrity)
				}
				if frame.ErrorClass == "action_integrity" {
					integrityErr = fmt.Errorf("%w: native effort control integrity failed", workflows.ErrActionIntegrity)
				} else {
					integrityErr = fmt.Errorf("native effort original authentication failed")
				}
			}
			if managed != nil {
				integrityErr = errors.Join(integrityErr, managed.complete(frame.Outputs))
			}
			stateMu.Lock()
			remaining := len(pending) + len(nativeWork)
			stateMu.Unlock()
			if remaining != 0 {
				integrityErr = errors.Join(integrityErr, fmt.Errorf("provider terminated with unresolved callbacks"))
			}
			identityChanged := frame.ProviderVersion != "" && frame.ProviderVersion != result.ProviderVersion
			if identityChanged {
				integrityErr = errors.Join(integrityErr, fmt.Errorf("bridge provider identity changed during turn"))
			}
			failed := frame.Status != workflows.RunStatusSucceeded
			if !failed && integrityErr != nil {
				return result, integrityErr
			}
			terminal = true
			result.Status = frame.Status
			result.ProviderStatus = frame.ProviderStatus
			if frame.ProviderVersion != "" && !identityChanged {
				result.ProviderVersion = frame.ProviderVersion
			}
			partial := result.Outputs
			result.Outputs = frame.Outputs
			if partial != nil {
				if result.Outputs == nil {
					result.Outputs = partial
				} else if _, ok := result.Outputs["usage"]; !ok {
					result.Outputs["usage"] = partial["usage"]
					result.Outputs["usage_incomplete"] = true
				}
			}
			// Arbitrary terminal output cannot supply this private protocol metadata.
			delete(result.Outputs, "provider_model_observation")
			if modelObservation != nil {
				if result.Outputs == nil {
					result.Outputs = map[string]any{}
				}
				result.Outputs["provider_model_observation"] = modelObservation
			}
			if failed {
				if effortTerminal {
					if result.Outputs == nil {
						result.Outputs = map[string]any{}
					}
					result.Outputs["usage"], result.Outputs["cost_usd"] = partial["usage"], partial["cost_usd"]
					result.Outputs["usage_incomplete"] = true
				}
				if managed != nil {
					if result.Outputs == nil {
						result.Outputs = map[string]any{}
					}
					// Rejected terminal accounting cannot replace earlier known usage.
					// Keeping the failed frame and cause grants no settlement authority.
					if integrityErr != nil && partial["usage"] != nil {
						result.Outputs["usage"] = partial["usage"]
					}
					result.Outputs["usage_incomplete"] = true
				}
				return result, errors.Join(fmt.Errorf("provider failed: %s", frame.Error), integrityErr)
			}
			if managed != nil && !effortTerminal && len(knownTerminal) == 1 {
				// A real terminal's known charge survives a later EOF, cleanup or
				// cancellation failure. This callback grants no settlement authority.
				if err := knownTerminal[0](result); err != nil {
					return result, err
				}
			}
			if high {
				if !effortReady || !effortStop || result.SessionID == "" {
					return result, fmt.Errorf("%w: native effort terminal lacks applied observations", workflows.ErrActionIntegrity)
				}
				result.TaskEffort = &workflows.NativeTaskEffortEvidence{Profile: workflows.ClaudeNativeHighProfile, Model: workflows.ClaudeNativeHighModel, Requested: "high", Applied: "high"}
			}
		case "usage":
			if result.Outputs == nil {
				result.Outputs = map[string]any{}
			}
			result.Outputs["usage"] = frame.Data["usage"]
			result.Outputs["usage_incomplete"] = true
			if emit != nil {
				emit(workflows.ProviderEvent{Type: frame.Type, SessionID: result.SessionID, Data: frame.Data})
			}
		case "skill_evidence", "skill_child_evidence", "skill_attempt_uncertainty":
			if input["skill"] == nil {
				return result, fmt.Errorf("unadmitted skill evidence")
			}
			if emit != nil {
				emit(workflows.ProviderEvent{Type: frame.Type, SessionID: frame.SessionID, Data: frame.Data})
			}
		case "session", "progress", "interrupted":
			if emit != nil {
				emit(workflows.ProviderEvent{Type: frame.Type, SessionID: result.SessionID, Data: frame.Data})
			}
		default:
			return result, fmt.Errorf("unknown bridge protocol frame %q", frame.Type)
		}
		select {
		case err := <-failures:
			return result, err
		default:
		}
	}
	if err := scanner.Err(); err != nil {
		return result, err
	}
	select {
	case err := <-failures:
		return result, err
	default:
	}
	if !terminal {
		return result, fmt.Errorf("bridge returned no terminal status")
	}
	return result, nil
}
