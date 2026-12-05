package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Each sequence owns its Steps map. A parallel join is the only place where
// branch-local results enter its parent's expression context.
func (e *Executor) executeStepSequence(ctx context.Context, steps []Step, prefix string, ec expressionContext, req RunRequest, slots chan struct{}) (string, error) {
	for i, step := range steps {
		path := stepPath(prefix, i)
		if step.ID == "" {
			step.ID = path
		}
		result, err := e.executeDeclaredStep(ctx, step, path, ec, req, slots)
		ec.Steps[step.ID] = result
		if err != nil && (isStepBlock(step) || !step.ContinueOnError || hardExecutionFailure(err) || (req.ordered && !e.observedNativeTaskFailure(ctx, step, result, ec))) {
			return result.Status, err
		}
		if result.Status == RunStatusWaiting && err == nil {
			return RunStatusWaiting, nil
		}
	}
	return RunStatusSucceeded, nil
}

func (e *Executor) executeDeclaredStep(ctx context.Context, step Step, path string, ec expressionContext, req RunRequest, slots chan struct{}) (result StepExecution, err error) {
	result = StepExecution{ID: step.ID, Status: RunStatusSucceeded}
	ec.Attempt = nil
	defer func() {
		result.Reuse = step.Reuse
		if onlyError(err, ErrExternalInputCanceled) {
			result.Status, result.Error, result.FailureClass, result.UnsafeFailureClass, result.WorkerUnsafeFailureClass, result.FailureIdentities, err = RunStatusWaiting, "", "", "", "", nil, nil
		} else if err != nil {
			result.Status, result.FailureClass, result.Error, result.UnsafeFailureClass, result.WorkerUnsafeFailureClass, result.FailureIdentities = executionFailureStatus(ctx, err), classifyFailure(err), err.Error(), unsafeFailureClass(err), unsafeWorkerFailureClass(err), failureIdentities(err)
		}
	}()
	if err = ctx.Err(); err != nil {
		return
	}
	if err = e.checkEffectAdmission(ctx, req.runID); err != nil {
		return
	}
	var allowed bool
	allowed, err = evalIf(step.If, ec)
	if err != nil {
		return
	}
	if !allowed {
		result.Status = RunStatusSkipped
		return
	}
	if e.nativePlan != nil {
		ec.nativePlanInputs = newNativePlanInputMaterialization(ctx)
		if err = e.VerifyNativePlan(ctx, ec.RunID); err != nil {
			return
		}
	}
	if err = validateReuseBindings(step, ec); err != nil {
		return
	}
	form := describeStep(step)
	if form.Kind == stepBlock {
		return e.executeStepBlock(ctx, step, path, ec, req, slots)
	}
	if form.Kind == stepConversation {
		return e.executeConversationStep(ctx, step, ec, req, slots)
	}
	if form.Kind == stepContainerAction {
		return e.executeContainerAction(ctx, step, ec, slots)
	}
	step, err = e.bindSkillOccurrence(ctx, step, ec)
	if err != nil {
		return
	}
	if form.Lifecycle || form.Checklist {
		return e.executeLifecycleStep(ctx, step, ec, slots, req.RetryUncertain, false)
	}
	if form.Kind == stepInputWait {
		return e.executeInputWait(ctx, step, ec)
	}
	if form.Kind == stepRegisteredAction {
		return e.executeApplicationAction(ctx, step, ec)
	}
	var attempt Attempt
	var reused bool
	journal, durable := e.Store.(Journal)
	if durable {
		if req.ordered || (step.Skill != nil && step.Skill.Occurrence != "") {
			attempt, reused, err = e.beginIterationStep(ctx, journal, step, ec, req.RetryUncertain)
		} else {
			attempt, reused, err = journal.Begin(ctx, req.runID, ec.JobID, step.ID, req.iteration, req.RetryUncertain)
		}
	}
	if err != nil {
		return
	}
	if reused {
		return attempt.Result, nil
	}
	result.StartedAt, result.AttemptID = time.Now().UTC(), attempt.ID
	if durable {
		ec.Attempt = &attempt
	}
	result.Outputs, err = e.executeStep(invocationContext(ctx, e.Store, ec.Attempt), step, ec, slots)
	result.FinishedAt = time.Now().UTC()
	if onlyError(err, ErrExternalInputCanceled) {
		result.Status, err = RunStatusWaiting, nil
	}
	if err != nil {
		result.Status, result.Error, result.FailureClass, result.UnsafeFailureClass, result.WorkerUnsafeFailureClass, result.FailureIdentities = executionFailureStatus(ctx, err), err.Error(), classifyFailure(err), unsafeFailureClass(err), unsafeWorkerFailureClass(err), failureIdentities(err)
	}
	if durable {
		if persistErr := journal.Complete(context.WithoutCancel(ctx), attempt, result); persistErr != nil {
			err = errors.Join(err, iterationPersistence(errors.Join(errStepPersistence, persistErr), req.ordered))
		}
	}
	return
}

func branchContext(ec expressionContext) (expressionContext, error) {
	// Preserve typed execution records and JSON numbers while detaching nested
	// output maps. Non-durable callers can supply values JSON cannot encode.
	data, err := json.Marshal(ec)
	if err != nil {
		return expressionContext{}, err
	}
	return decodeBranchContext(data)
}

func decodeBranchContext(data []byte) (expressionContext, error) {
	var copy expressionContext
	if err := decodeJSONWithNumbers(data, &copy); err != nil {
		return expressionContext{}, err
	}
	if copy.Steps == nil {
		copy.Steps = map[string]StepExecution{}
	}
	copy.Attempt = nil
	return copy, nil
}

func (e *Executor) executeStepBlock(ctx context.Context, step Step, path string, ec expressionContext, req RunRequest, slots chan struct{}) (result StepExecution, err error) {
	result = StepExecution{ID: step.ID, Status: RunStatusSucceeded, StartedAt: time.Now().UTC()}
	// Validate the shared snapshot before recording or dispatching any branch.
	// Decode only admitted branches, so queued branches retain no context copy.
	var snapshot []byte
	if step.Parallel != nil {
		snapshot, err = json.Marshal(ec)
		if err == nil {
			_, err = decodeBranchContext(snapshot)
		}
		if err != nil {
			result.FinishedAt = time.Now().UTC()
			return result, fmt.Errorf("parallel branch snapshot: %w", err)
		}
	}
	journal, durable := e.Store.(Journal)
	var attempt Attempt
	var reused bool
	if durable {
		// Orchestration has no effects. Children retain their independent replay
		// guards; a completed block is reconstructed from those child receipts.
		if j := blockJournal(e.Store); j != nil {
			attempt, reused, err = j.BeginBlock(ctx, req.runID, ec.JobID, step.ID, req.iteration)
		} else {
			attempt, reused, err = journal.Begin(ctx, req.runID, ec.JobID, step.ID, req.iteration, true)
			if err == nil && !reused {
				attempt.Phase = "orchestration"
				err = journal.RecordAttempt(ctx, attempt)
			}
		}
		if err != nil {
			return result, err
		}
		result.AttemptID = attempt.ID
	}
	if step.Sequence != nil {
		result.Status, err = e.executeStepSequence(ctx, step.Sequence, path+"_sequence", ec, req, slots)
	} else {
		type branchResult struct {
			index  int
			result StepExecution
			steps  map[string]StepExecution
			err    error
		}
		children := make([]branchResult, len(step.Parallel))
		branchCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		window, childCtx := orchestrationChildren(branchCtx, len(children))
		done := make(chan branchResult, window)
		next, active := 0, 0
		for next < len(children) || active > 0 {
			for next < len(children) && active < window && branchCtx.Err() == nil {
				i := next
				next++
				child := step.Parallel[i]
				childPath := stepPath(path+"_parallel", i)
				if child.ID == "" {
					child.ID = childPath
				}
				childEC, snapshotErr := decodeBranchContext(snapshot)
				if snapshotErr != nil {
					err = errors.Join(err, fmt.Errorf("parallel branch snapshot: %w", snapshotErr))
					cancel()
					break
				}
				observeOrchestration(branchCtx, orchestrationObservation{phase: "snapshot", kind: "branches"})
				active++
				execute := func() {
					r, failure := e.executeDeclaredStep(childCtx, child, childPath, childEC, req, slots)
					childEC.Steps[child.ID] = r
					// The join needs only new descendants, not a retained copy of
					// every incoming result for each completed branch.
					for id := range ec.Steps {
						delete(childEC.Steps, id)
					}
					// A continued leaf failure is a completed branch. Structural
					// branches propagate all unhandled errors from their sequences.
					if failure != nil && !isStepBlock(child) && child.ContinueOnError && !hardExecutionFailure(failure) && (!req.ordered || e.observedNativeTaskFailure(childCtx, child, r, childEC)) {
						failure = nil
					}
					done <- branchResult{i, r, childEC.Steps, failure}
				}
				if window == 1 {
					execute()
				} else {
					go execute()
				}
			}
			if active == 0 {
				break
			}
			observeOrchestration(branchCtx, orchestrationObservation{phase: "wait", kind: "branches", width: len(children), active: active})
			child := <-done
			active--
			children[child.index] = child
			if child.err != nil {
				cancel()
			}
		}
		// Queued branches have no attempt, effect, or branch-local context. Keep
		// declaration order and identities in the aggregate even on cancellation.
		for i := next; i < len(children); i++ {
			id := step.Parallel[i].ID
			if id == "" {
				id = stepPath(path+"_parallel", i)
			}
			failure := branchCtx.Err()
			children[i] = branchResult{index: i, result: StepExecution{ID: id, Status: executionFailureStatus(branchCtx, failure), Error: failure.Error(), FailureClass: classifyFailure(failure)}, err: failure}
		}
		ordered := make([]any, 0, len(children))
		// Join all causes once. A left-deep join chain makes recursive failure
		// classification repeatedly scan every preceding branch on wide blocks.
		failures := make([]error, 0, len(children)+1)
		failures = append(failures, err)
		for _, child := range children {
			for id, observed := range child.steps {
				if _, incoming := ec.Steps[id]; !incoming {
					ec.Steps[id] = observed
				}
			}
			ordered = append(ordered, map[string]any{"id": child.result.ID, "status": child.result.Status})
			if child.result.Status == RunStatusWaiting {
				result.Status = RunStatusWaiting
			}
			failures = append(failures, child.err)
		}
		err = errors.Join(failures...)
		result.Outputs = map[string]any{"branches": ordered}
	}
	result.FinishedAt = time.Now().UTC()
	if err != nil {
		result.Status, result.Error, result.FailureClass, result.UnsafeFailureClass, result.WorkerUnsafeFailureClass, result.FailureIdentities = executionFailureStatus(ctx, err), err.Error(), classifyFailure(err), unsafeFailureClass(err), unsafeWorkerFailureClass(err), failureIdentities(err)
	}
	if durable && !reused {
		if persistErr := journal.Complete(context.WithoutCancel(ctx), attempt, result); persistErr != nil {
			err = errors.Join(err, iterationPersistence(errors.Join(errStepPersistence, persistErr), req.ordered))
		}
	}
	return result, err
}

type stepBlockJournal interface {
	BeginBlock(context.Context, string, string, string, int) (Attempt, bool, error)
}

func blockJournal(store RunStore) stepBlockJournal {
	if wrapped, ok := store.(redactedStore); ok {
		return blockJournal(wrapped.Journal)
	}
	j, _ := store.(stepBlockJournal)
	return j
}
