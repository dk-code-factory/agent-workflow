package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

// nativeRole is resolved from the admitted runner, never current workspace
// configuration. Runners predating runtime selection retain Codex behavior.
func (e *Executor) nativeRole() string {
	if selector, ok := e.Agents.(interface{ NativeTaskRole() string }); ok {
		return selector.NativeTaskRole()
	}
	return "codex"
}

type AgentTaskDispatch struct {
	Reference string         `json:"agent"`
	Operation string         `json:"operation"`
	Input     AgentTaskInput `json:"input"`
}
type AgentTaskInput struct {
	Skill      *SkillInvocation     `json:"skill,omitempty"`
	Workspace  string               `json:"workspace,omitempty"`
	Prompt     string               `json:"prompt"`
	Input      any                  `json:"input,omitempty"`
	Output     *AgentOutputContract `json:"output,omitempty"`
	Model      string               `json:"model,omitempty"`
	Turns      int                  `json:"turns,omitempty"`
	Definition *AgentDefinition     `json:"definition,omitempty"`
}

func (e *Executor) executeAgentTask(ctx context.Context, step Step, ec expressionContext, request AgentRequest) (map[string]any, error) {
	if e.Workers == nil || ec.Attempt == nil {
		return nil, fmt.Errorf("agent/run requires controller-owned durable workers")
	}
	owner := nativeString(ec.Metadata, "origin_run_id")
	if owner == "" {
		owner = ec.RunID
	}
	logical := nativeString(ec.Metadata, "iteration_logical_run_id")
	if logical == "" {
		logical = ec.RunID
	}
	coordinate := []any{owner, logical, ec.JobID, step.ID, ec.IterationNumber}
	if request.Skill != nil && request.Skill.Occurrence != "" {
		coordinate = append(coordinate, request.Skill.ID)
	}
	reference := "agent_" + actionHash(coordinate)[:32]
	args, err := renderMap(step.With, ec)
	if err != nil {
		return nil, err
	}
	if selection, ok := args["agent"].(map[string]any); ok {
		definition, ok := selectedAgentDefinition(step.Definitions, selection["select"])
		if !ok {
			return nil, fmt.Errorf("unknown admitted agent definition selection: %v", selection["select"])
		}
		request.Definition = definition
	} else if step.Definition == nil {
		reference, _ = args["agent"].(string)
		if !strings.HasPrefix(reference, "agent_") {
			return nil, fmt.Errorf("with.agent expression must return an admitted agent reference")
		}
		worker, err := e.Workers.Get(ctx, owner, reference)
		if err != nil {
			return nil, err
		}
		if worker.Definition == nil || worker.Role != request.AgentID || worker.SessionID == "" {
			return nil, fmt.Errorf("%w: invalid agent session binding", ErrActionIntegrity)
		}
		if request.Workspace != "" && request.Workspace != worker.TaskWorkspace {
			return nil, fmt.Errorf("%w: agent workspace binding changed", ErrActionIntegrity)
		}
		request.Workspace = worker.TaskWorkspace
		request.Definition = worker.Definition
		if request.Skill != nil && actionHash(request.Skill) != actionHash(worker.Skill) {
			return nil, fmt.Errorf("%w: agent skill binding changed", ErrActionIntegrity)
		}
		request.Skill = worker.Skill
	}
	if request.Skill != nil && request.Skill.Workspace != "" && request.Workspace != request.Skill.Workspace {
		return nil, fmt.Errorf("%w: admitted skill workspace changed", ErrActionIntegrity)
	}
	if err := validateNativeTaskEffort(request.Definition); err != nil {
		return nil, err
	}
	if request.Definition != nil && request.Definition.NativeEffortProfile != "" && (request.Skill != nil || request.RepairOnly || request.Output != nil && request.Output.RepairAttempts > 0 || request.Model != "" && request.Model != request.Definition.Model) {
		return nil, fmt.Errorf("native high effort requires its original model, no skills or repairs")
	}
	if err := validateNativeTaskPolicy(request.Definition); err != nil {
		return nil, err
	}
	if request.Definition != nil && request.Definition.NativePolicy != nil && (request.Skill != nil || request.RepairOnly || request.Output != nil && request.Output.RepairAttempts > 0) {
		return nil, fmt.Errorf("native read-only tasks require no skills or repair turns; set output.repair-attempts: 0")
	}
	if request.Skill != nil {
		if request.Model == "" {
			request.Model = request.Skill.Model
		} else if request.Model != request.Skill.Model {
			return nil, fmt.Errorf("%w: admitted skill model changed", ErrActionIntegrity)
		}
		if request.Output != nil && request.Output.RepairAttempts > 0 {
			return nil, fmt.Errorf("selected-skill output repairs are unverified; set output.repair-attempts: 0")
		}
	}
	if request.Model == "" && request.Definition != nil && request.Definition.Model != "" {
		request.Model = request.Definition.Model
	}
	if e.nativePlan != nil {
		engine, ok := e.Agents.(NativePlanEngine)
		if !ok {
			return nil, nativePlanInvalid()
		}
		if gate, ok := engine.(interface {
			AdmitNativePlanOccurrence(context.Context, *NativePlanCapture, json.RawMessage, AgentRequest) (AgentRequest, error)
		}); ok {
			request, err = gate.AdmitNativePlanOccurrence(ctx, e.nativePlan.Capture, e.nativePlan.Engine, request)
		} else {
			var controls NativePlanStructuralControls
			controls, _, _, err = engine.NativePlanControls(ctx, e.nativePlan.Capture, e.nativePlan.Engine)
			if err == nil && controls.Occurrence != nil {
				request, err = controls.Occurrence(request)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	operation := actionHash([]any{coordinate, ec.Attempt.InputFingerprint, request.RepairOnly, ec.Attempt.RepairCount})
	dispatch := &AgentTaskDispatch{Reference: reference, Operation: operation, Input: AgentTaskInput{Skill: request.Skill, Workspace: request.Workspace, Prompt: request.Prompt, Input: request.Input, Output: request.Output, Model: request.Model, Turns: request.Turns, Definition: request.Definition}}
	if _, err := AgentTaskPrompt(request.Prompt, request.Input); err != nil {
		return nil, err
	}
	containsSecret, err := containsCredential(dispatch.Input, e.redactions(ec.Secrets))
	if err != nil {
		return nil, err
	}
	if containsSecret {
		return nil, fmt.Errorf("agent task inputs must use credential references, not secret values")
	}
	if ec.Attempt.AgentTask != nil && ec.Attempt.AgentTask.Operation == operation && actionHash(ec.Attempt.AgentTask) != actionHash(dispatch) {
		return nil, fmt.Errorf("%w: task dispatch inputs changed", ErrActionIntegrity)
	}
	// Existing dispatch messages were validated before their first enqueue.
	// Reuse them without revalidating or replaying completed provider work.
	if validator, ok := e.Agents.(interface {
		ValidateNativeOutput(*AgentOutputContract) error
	}); ok {
		_, lookupErr := e.Workers.taskMessage(ctx, reference, operation)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			if modelValidator, ok := e.Agents.(interface{ ValidateNativeModel(any) error }); ok {
				if err := modelValidator.ValidateNativeModel(args["model"]); err != nil {
					return nil, err
				}
			}
			if err := validator.ValidateNativeOutput(request.Output); err != nil {
				return nil, err
			}
		} else if lookupErr != nil {
			return nil, lookupErr
		}
	}
	ec.Attempt.AgentTask = dispatch
	if err = e.Store.(Journal).RecordAttempt(ctx, *ec.Attempt); err != nil {
		return nil, errors.Join(errStepPersistence, err)
	}
	e.Workers.registerTaskSecrets(owner, e.redactions(ec.Secrets))
	fence, _ := ctx.Value(fenceKey{}).(executionFence)
	worker, err := e.Workers.Spawn(ctx, WorkerSpec{RunID: owner, Role: request.AgentID, StableID: reference, TaskWorkspace: request.Workspace, Owner: fence.owner, Skill: request.Skill, Definition: request.Definition, Turns: request.Turns})
	if err != nil {
		return nil, err
	}
	// An unchanged dispatch receipt is readable even after the producer closed.
	var outcome WorkerMessage
	operationID := operation
	taskRequest := request
	for recovered := 0; recovered <= e.Workers.Limits.MaxTurns; recovered++ {
		existing, lookupErr := e.Workers.taskMessage(ctx, worker.ID, operationID)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return nil, lookupErr
		}
		if errors.Is(lookupErr, sql.ErrNoRows) && (worker.Status == "closed" || worker.Status == RunStatusNeedsAttention) {
			if err = e.Workers.reopenAgentTask(ctx, owner, worker.ID, request.AgentID); err != nil {
				return nil, err
			}
			worker, err = e.Workers.Get(ctx, owner, worker.ID)
			if err != nil {
				return nil, err
			}
		}
		message := existing
		if errors.Is(lookupErr, sql.ErrNoRows) {
			message, err = e.Workers.sendTask(ctx, owner, worker.ID, operationID, taskRequest)
			if err != nil {
				return nil, err
			}
		}
		outcome, err = e.Workers.WaitMessage(ctx, WorkerWaitRequest{RunID: owner, OperationID: operationID, WorkerID: worker.ID, MessageID: message.ID, Deadline: message.EnqueuedAt.Add(worker.TurnDuration)})
		if err != nil && (ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)) {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			joined := e.Workers.joinCanceledTask(cleanup, owner, worker.ID, message.ID)
			if joined != nil {
				cancel()
				return nil, errors.Join(process.ErrCleanup, joined)
			}
			retained, lookup := e.Workers.taskMessage(cleanup, worker.ID, operationID)
			if lookup == nil {
				outcome = retained
			}
			if lookup == nil && retained.Status == RunStatusFailed {
				outcome, err = e.Workers.WaitMessage(cleanup, WorkerWaitRequest{RunID: owner, OperationID: operationID, WorkerID: worker.ID, MessageID: message.ID, Deadline: message.EnqueuedAt.Add(worker.TurnDuration)})
			}
			cancel()
		}
		if outcome.ID != "" {
			if err := validateRetainedNativeTaskEffort(worker, outcome); err != nil {
				return nil, err
			}
			if policyErr := validateRetainedNativeTaskPolicy(worker, outcome); policyErr != nil {
				return nil, policyErr
			}
		}
		if err != nil {
			outputs, _ := cloneJSONValue(outcome.Result.Outputs).(map[string]any)
			if outputs == nil {
				outputs = map[string]any{}
			}
			delete(outputs, "session_id")
			outputs["agent"] = reference
			return outputs, err
		}
		// Losing a continued failure's completion cannot substitute a provider
		// retry before YAML observes it. A committed failed step, however, retains
		// the explicit --retry-uncertain continuation contract.
		uncheckpointedFailure := false
		if step.ContinueOnError && outcome.Status == RunStatusFailed {
			attempts, loadErr := lifecycleAttempts(ctx, e.Store, ec.RunID)
			if loadErr != nil {
				return nil, loadErr
			}
			found := false
			for _, prior := range attempts {
				if prior.ID == outcome.TaskAttemptID {
					found = true
					uncheckpointedFailure = prior.Result.Status != RunStatusFailed
					break
				}
			}
			if !found && nativeString(ec.Metadata, "iteration_logical_run_id") != "" {
				// A new physical item can recover the original logical dispatch.
				// Bind the exact attempt, originating run and logical coordinates;
				// another worker's failure cannot authorize replay or disposition.
				var raw []byte
				lookup := e.Workers.Store.db.QueryRowContext(ctx, `SELECT a.record FROM attempts a JOIN runs r ON r.id=a.run_id WHERE a.id=? AND json_extract(CAST(r.snapshot AS TEXT),'$.metadata.origin_run_id')=? AND json_extract(CAST(r.snapshot AS TEXT),'$.metadata.iteration_logical_run_id')=?`, outcome.TaskAttemptID, owner, nativeString(ec.Metadata, "iteration_logical_run_id")).Scan(&raw)
				if lookup != nil && !errors.Is(lookup, sql.ErrNoRows) {
					return nil, lookup
				}
				var prior Attempt
				if lookup == nil && decodeJSONWithNumbers(raw, &prior) == nil && prior.JobID == ec.JobID && prior.StepID == step.ID && prior.Iteration == ec.IterationNumber && prior.InputFingerprint == ec.Attempt.InputFingerprint && prior.AgentTask != nil && actionHash(prior.AgentTask) == actionHash(dispatch) {
					found = true
					uncheckpointedFailure = true
				}
			}
			if !found {
				return nil, fmt.Errorf("%w: original failed task attempt unavailable", ErrActionIntegrity)
			}
		}
		if outcome.Status == RunStatusSucceeded || uncheckpointedFailure || ec.Attempt.Number <= 1 || errors.Is(lookupErr, sql.ErrNoRows) {
			break
		}
		if outcome.UnsafeFailureClass != "" && outcome.UnsafeFailureClass != "canceled" {
			break
		}
		if err = e.Workers.reopenAgentTask(ctx, owner, worker.ID, request.AgentID); err != nil {
			return nil, err
		}
		worker, err = e.Workers.Get(ctx, owner, worker.ID)
		if err != nil {
			return nil, err
		}
		operationID = actionHash([]any{outcome.ID, "explicit-session-continuation"})
		taskRequest.Prompt = request.Prompt
	}

	outputs, _ := cloneJSONValue(outcome.Result.Outputs).(map[string]any)
	if outputs == nil {
		outputs = map[string]any{}
	}
	delete(outputs, "session_id")
	outputs["agent"] = reference
	outputs["queue_time_ms"] = outcome.QueueTimeMS
	if outcome.Status != RunStatusSucceeded {
		if outcome.Status == RunStatusFailed && (outcome.UnsafeFailureClass == "" || outcome.UnsafeFailureClass == "canceled") && acknowledgeableFailure(outcome.FailureClass) {
			// Wait receipts freeze the result before acknowledgement. Reload only
			// its observation receipt, preserving the original message generation.
			current, loadErr := e.Workers.taskMessage(context.WithoutCancel(ctx), reference, operationID)
			if loadErr != nil {
				return outputs, loadErr
			}
			observed, retained := outcome, current
			observed.FailureAcknowledgement, retained.FailureAcknowledgement = nil, nil
			if actionHash(observed) != actionHash(retained) {
				return outputs, fmt.Errorf("%w: authoritative task failure changed", ErrActionIntegrity)
			}
			if err = managedWorkerHold(context.WithoutCancel(ctx), e.Workers.Store.db, reference); err != nil {
				return outputs, err
			}
			if current.FailureAcknowledgement != nil {
				if !nativeTaskFailureAcknowledged(current) {
					return outputs, fmt.Errorf("%w: task failure observation receipt changed", ErrActionIntegrity)
				}
			} else if _, ackErr := e.Workers.acknowledgeFailure(context.WithoutCancel(ctx), WorkerFailureRequest{RunID: owner, WorkerID: reference, MessageID: outcome.ID, Owner: fence.owner, Generation: fence.generation, RequestID: actionHash([]any{outcome.RequestID, "task-result-observed"}), Reason: "pipeline observed the durable task error", Evidence: actionHash(outcome.Result)}, operationID); ackErr != nil {
				return outputs, ackErr
			}
		}
		status := outcome.Status
		if outcome.FailureClass == "needs_attention" {
			status = RunStatusNeedsAttention
		}
		return outputs, lifecycleError(StepExecution{Status: status, Error: outcome.Error, FailureClass: outcome.FailureClass, UnsafeFailureClass: outcome.UnsafeFailureClass})
	}
	return outputs, nil
}

func (e *Executor) settleAgentTask(ctx context.Context, ec expressionContext, life *StepLifecycle) error {
	if e.Workers == nil || ec.Attempt == nil || ec.Attempt.AgentTask == nil {
		return nil
	}
	dispatch := ec.Attempt.AgentTask
	owner := nativeString(ec.Metadata, "origin_run_id")
	if owner == "" {
		owner = ec.RunID
	}
	messages, err := e.Workers.Messages(ctx, owner, dispatch.Reference)
	if err != nil {
		return err
	}
	for _, msg := range messages {
		if msg.RequestID != dispatch.Operation || msg.Status != RunStatusFailed || msg.FailureAcknowledgement != nil {
			continue
		}
		fence, _ := ctx.Value(fenceKey{}).(executionFence)
		evidence, _ := json.Marshal(life)
		proof := actionHash(string(evidence))
		_, err = e.Workers.AcknowledgeFailure(ctx, WorkerFailureRequest{RunID: owner, WorkerID: dispatch.Reference, MessageID: msg.ID, Owner: fence.owner, Generation: fence.generation, RequestID: actionHash([]any{dispatch.Operation, "recovered"}), Reason: "pipeline onError accepted a verified replacement", Evidence: proof})
		return err
	}
	return nil
}

// Reopen only a known original session after owned work and tool effects have
// settled. This changes no grants, state owner, definition, or remaining turns.
func (m *WorkerManager) reopenAgentTask(ctx context.Context, run, id, role string) error {
	return m.reopenAgentTaskChecked(ctx, run, id, role, nil)
}

// expected is a request-local fence checked in the same transaction as reopening.
// Ordinary native delivery retains the existing reopen guards without a hook.
func (m *WorkerManager) reopenAgentTaskChecked(ctx context.Context, run, id, role string, expected func(*sql.Tx) error) error {
	m.mu.Lock()
	done := m.done[id]
	m.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active[id] != nil {
		return fmt.Errorf("%w: session still has an active owner", ErrActionIntegrity)
	}
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return fmt.Errorf("%w: %v", ErrActionIntegrity, err)
	}
	if err = checkEffectAdmission(ctx, tx, run); err != nil {
		return err
	}
	var allowed int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM runs r JOIN executions e ON e.run_id=r.id AND e.generation=r.generation WHERE r.id=? AND r.status='running' AND e.finalizing=0`, run).Scan(&allowed); err != nil {
		return err
	}
	if allowed != 1 {
		return fmt.Errorf("%w: originating execution is inactive", ErrActionIntegrity)
	}
	var raw []byte
	var worker Worker
	if err = tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=?", id, run).Scan(&raw); err != nil {
		return err
	}
	if err = decodeJSONWithNumbers(raw, &worker); err != nil {
		return err
	}
	if err = checkNativeHandleWorkerAdmission(ctx, tx, id); err != nil {
		return err
	}
	// A continuation owns this session's producers, not healthy parallel
	// sessions in the same originating run. Check inside the reopen transaction.
	var pendingEffects int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM tool_calls WHERE run_id=? AND status IN ('dispatched','uncertain') AND invocation_id IN (SELECT id FROM messages WHERE worker_id=?)`, run, id).Scan(&pendingEffects); err != nil {
		return err
	}
	if pendingEffects != 0 {
		return ErrUncertainTool
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM invocations WHERE run_id=? AND state!='cleaned' AND (COALESCE(json_extract(CAST(record AS TEXT),'$.logical_invocation_id'),'')='' OR json_extract(CAST(record AS TEXT),'$.logical_invocation_id') IN (SELECT id FROM messages WHERE worker_id=?))`, run, id).Scan(&pendingEffects); err != nil {
		return err
	}
	if pendingEffects != 0 {
		return fmt.Errorf("%w: session invocation cleanup is unresolved", process.ErrCleanup)
	}
	if worker.Definition == nil || worker.Role != role || worker.SessionID == "" {
		return fmt.Errorf("%w: original agent session binding is unknown", ErrActionIntegrity)
	}
	if err = managedWorkerHold(ctx, tx, worker.ID); err != nil {
		return err
	}
	if worker.Status != "closed" && worker.Status != RunStatusNeedsAttention {
		if expected != nil {
			return fmt.Errorf("%w: original session status changed", ErrActionIntegrity)
		}
		return nil
	}
	var pending int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE worker_id=? AND status IN ('queued','running')", id).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return fmt.Errorf("%w: agent has unresolved mailbox work", ErrActionIntegrity)
	}
	if worker.Remaining <= 0 {
		return fmt.Errorf("agent turn allowance exhausted")
	}
	if expected != nil {
		if err = expected(tx); err != nil {
			return err
		}
	}
	worker.Status = "idle"
	if worker.SessionOwnerID == "" {
		worker.SessionOwnerID = worker.ID
	}
	raw, err = json.Marshal(worker)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE workers SET status=?,record=? WHERE id=?", worker.Status, raw, id); err != nil {
		return err
	}
	if err = addEvent(ctx, tx, run, "agent.session_reopened", map[string]any{"agent": id, "remaining_turns": worker.Remaining}); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	m.notify()
	m.notifyWaiters()
	return nil
}

func (m *WorkerManager) taskMessage(ctx context.Context, worker, operation string) (WorkerMessage, error) {
	var raw []byte
	var message WorkerMessage
	err := m.Store.db.QueryRowContext(ctx, "SELECT record FROM messages WHERE worker_id=? AND request_id=?", worker, operation).Scan(&raw)
	if err == nil {
		err = decodeJSONWithNumbers(raw, &message)
	}
	return message, err
}

func (m *WorkerManager) registerTaskSecrets(run string, values map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.taskSecrets == nil {
		m.taskSecrets = map[string]map[string]string{}
	}
	if m.taskSecrets[run] == nil {
		m.taskSecrets[run] = map[string]string{}
	}
	for k, v := range values {
		m.taskSecrets[run][actionHash([]any{k, v})] = v
	}
}
func (m *WorkerManager) taskRedactions(run string, values map[string]string) map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for k, v := range values {
		out[k] = v
	}
	for k, v := range m.taskSecrets[run] {
		out["task:"+k] = v
	}
	return out
}

// Cancel and join the exact message before permitting recovery effects. A
// queued turn is durably withdrawn so a later capacity grant cannot launch it.
func (m *WorkerManager) joinCanceledTask(ctx context.Context, run, worker, message string) error {
	m.mu.Lock()
	done, err := m.cancelTaskLocked(ctx, run, worker, message)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (m *WorkerManager) cancelTaskLocked(ctx context.Context, run, worker, message string) (<-chan struct{}, error) {
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, `SELECT m.record FROM messages m JOIN workers w ON w.id=m.worker_id WHERE m.id=? AND m.worker_id=? AND w.run_id=?`, message, worker, run).Scan(&raw); err != nil {
		return nil, err
	}
	var target WorkerMessage
	if err = decodeJSONWithNumbers(raw, &target); err != nil {
		return nil, err
	}
	var active string
	err = tx.QueryRowContext(ctx, "SELECT id FROM messages WHERE worker_id=? AND status='running'", worker).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var done <-chan struct{}
	if (active == message || active == "") && m.activeRuns[worker] == run {
		if cancel := m.active[worker]; cancel != nil {
			cancel()
		}
		done = m.done[worker]
	}
	if target.Status == "queued" {
		target.Status, target.FailureClass = RunStatusCanceled, "canceled"
		target.Error = "task wait ended before provider admission"
		target.FinishedAt = time.Now().UTC()
		raw, err = json.Marshal(target)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE messages SET status=?,record=? WHERE id=? AND status='queued'", target.Status, raw, message); err != nil {
			return nil, err
		}
	}
	return done, tx.Commit()
}

// Ordered pipelines may disposition an explicitly continued native task error
// only after its exact ordinary failure has an authoritative observation receipt.
// Unsafe outcomes and unrelated effects retain the ordered iteration barrier.
func (e *Executor) observedNativeTaskFailure(ctx context.Context, step Step, result StepExecution, ec expressionContext) bool {
	if step.Uses != "agent/run" || e.Workers == nil || result.UnsafeFailureClass != "" || !acknowledgeableFailure(result.FailureClass) {
		return false
	}
	switch result.FailureClass {
	case "provider_failure", "usage_exhausted", "limit":
	default:
		return false
	}
	if result.Lifecycle != nil {
		for _, handlers := range result.Lifecycle.Handlers {
			for _, handler := range handlers {
				if handler.Status != RunStatusSucceeded && handler.Status != RunStatusSkipped {
					return false
				}
			}
		}
	}
	owner := nativeString(ec.Metadata, "origin_run_id")
	if owner == "" {
		owner = ec.RunID
	}
	reference := nativeString(result.Outputs, "agent")
	if reference == "" {
		return false
	}
	if managedWorkerHold(ctx, e.Workers.Store.db, reference) != nil {
		return false
	}
	// A recovered physical attempt can refer to the original failed turn. Bind
	// its exact retained dispatch rather than accepting any failure on this agent.
	attempts, err := lifecycleAttempts(ctx, e.Store, ec.RunID)
	if err != nil {
		return false
	}
	var dispatch *AgentTaskDispatch
	for _, attempt := range attempts {
		if attempt.ID == result.AttemptID && attempt.RunID == ec.RunID && (ec.JobID == "" || attempt.JobID == ec.JobID) && (step.ID == "" || attempt.StepID == step.ID) {
			dispatch = attempt.AgentTask
			if hasChecklist(step) {
				// The orchestration receipt binds the exact failed native child;
				// unrelated turns on the same session cannot supply its observation.
				dispatch = nil
				for _, child := range attempts {
					if child.ID == attempt.ChecklistFailure && child.RunID == attempt.RunID && child.JobID == attempt.JobID && child.Iteration == attempt.Iteration && strings.HasPrefix(child.StepID, attempt.StepID+"/checklist/") {
						dispatch = child.AgentTask
						break
					}
				}
			}
			break
		}
	}
	if dispatch == nil || dispatch.Reference != reference || dispatch.Operation == "" {
		return false
	}
	messages, err := e.Workers.Messages(ctx, owner, reference)
	if err != nil {
		return false
	}
	operations := map[string]bool{dispatch.Operation: true}
	for _, message := range messages {
		if !operations[message.RequestID] {
			continue
		}
		if (message.Status == "interrupted" || message.Status == RunStatusCanceled) && (message.UnsafeFailureClass == "" || message.UnsafeFailureClass == "canceled") {
			operations[actionHash([]any{message.ID, "explicit-session-continuation"})] = true
		}
		if message.Status == RunStatusFailed && message.FailureClass == result.FailureClass && message.Error == result.Error && message.UnsafeFailureClass == "" &&
			message.Prompt == dispatch.Input.Prompt && actionHash([]any{message.Input, message.Output, message.Model}) == actionHash([]any{dispatch.Input.Input, dispatch.Input.Output, dispatch.Input.Model}) && nativeTaskFailureAcknowledged(message) {
			return true
		}
	}
	return false
}

func nativeTaskFailureAcknowledged(message WorkerMessage) bool {
	ack := message.FailureAcknowledgement
	return ack != nil && ack.MessageID == message.ID && ack.Generation == message.Generation && !ack.AcknowledgedAt.IsZero() &&
		ack.RequestID == actionHash([]any{message.RequestID, "task-result-observed"}) && ack.Reason == "pipeline observed the durable task error" && ack.Evidence == actionHash(message.Result)
}

func agentTaskMessage(args map[string]any) (string, error) {
	prompt := nativeString(args, "prompt")
	if prompt == "" {
		prompt = nativeString(args, "message")
	}
	if prompt == "" {
		return "", fmt.Errorf("agent prompt is empty or not a string")
	}
	return prompt, nil
}

func agentTaskOutputPrompt(prompt string, contract *AgentOutputContract) string {
	if contract != nil {
		prompt += "\n\n" + contract.Instruction()
	}
	return prompt
}

// AgentTaskPrompt bounds the exact prompt sent to the provider, including typed input.
func AgentTaskPrompt(prompt string, input any) (string, error) {
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return "", err
		}
		prompt += "\n\nTask input (JSON):\n" + string(data)
	}
	if len(prompt) > 1<<20 {
		return "", fmt.Errorf("prompt including task input exceeds 1 MiB")
	}
	return prompt, nil
}

func agentTaskTurns(value any) (int, error) {
	if value == nil {
		return 0, nil
	}
	if _, stringValue := value.(string); !stringValue {
		if number, ok := parseSchemaDecimal(value); ok {
			if turns, ok := number.boundedInt(); ok && turns > 0 && turns <= 1<<31-1 {
				return turns, nil
			}
		}
	}
	return 0, fmt.Errorf("with.turns must be a positive integer no greater than 2147483647")
}
