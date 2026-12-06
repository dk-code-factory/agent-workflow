package workflows

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
)

// Static reusable calls execute the first ordinary job iteration. Repeated and
// foreach calls remain outside the native structural subset.
const initialJobIteration = 1

func legacyReusableChildID(parent, job string, iteration int) string {
	hash := sha256.Sum256([]byte(parent + "/" + job + fmt.Sprint(iteration)))
	return hex.EncodeToString(hash[:16])
}

func reusableChildID(parent, job string, iteration int) string {
	// Keep the unique static-call IDs used by retained native plan families.
	// Repeated iterations need a delimiter to distinguish a/11 from a1/1.
	if iteration == initialJobIteration {
		return legacyReusableChildID(parent, job, iteration)
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", parent, job, iteration)))
	return hex.EncodeToString(hash[:16])
}

// Old repeated children remain reusable only when their retained call edge
// proves the intended invocation. A collided record for another edge is absent
// from this invocation; an unqualified old record cannot authorize replay.
func loadReusableChild(ctx context.Context, journal Journal, parent, job string, iteration int) (*Run, Snapshot, error) {
	id := reusableChildID(parent, job, iteration)
	run, snap, err := journal.Load(ctx, id)
	legacy := false
	if errors.Is(err, sql.ErrNoRows) && iteration != initialJobIteration {
		id, legacy = legacyReusableChildID(parent, job, iteration), true
		run, snap, err = journal.Load(ctx, id)
	}
	if err != nil {
		return nil, Snapshot{}, err
	}
	edge := reusableInvocation{ParentRunID: parent, JobID: job, Iteration: iteration}
	if snap.ReusableInvocation != nil && *snap.ReusableInvocation != edge {
		if legacy {
			return nil, Snapshot{}, sql.ErrNoRows
		}
		return nil, Snapshot{}, fmt.Errorf("%w: reusable child invocation changed", ErrActionIntegrity)
	}
	if run.ID != id || iteration != initialJobIteration && snap.ReusableInvocation == nil {
		return nil, Snapshot{}, fmt.Errorf("%w: reusable child invocation missing", ErrActionIntegrity)
	}
	return run, snap, nil
}

// inputRepeatLimit reads the admitted bound without reevaluating expressions.
// An unstarted job has no pin and cannot establish suspended descendant evidence.
func (e *Executor) inputRepeatLimit(ctx context.Context, run, logical, job string, repeat *Repeat) (int, error) {
	if repeat == nil {
		return 1, nil
	}
	if repeat.MaxAttemptsExpression == "" {
		return repeat.MaxAttempts, nil
	}
	journal := iterationJournal(e.Store)
	if journal == nil {
		return 0, fmt.Errorf("%w: suspended repeat journal missing", ErrActionIntegrity)
	}
	checkpoint, err := journal.IterationRun(ctx, run, logical, "$repeat/"+job)
	if err != nil {
		return 0, err
	}
	pinned, err := journal.IterationPlan(ctx, checkpoint, "$repeat/"+job)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if pinned.ResolvedBound < 1 || pinned.ResolvedBound > 100 || actionHash(pinned) != actionHash(repeatBoundPlan(checkpoint, "$repeat/"+job, repeat, pinned.ResolvedBound)) {
		return 0, fmt.Errorf("%w: suspended repeat bound changed for %s", ErrActionIntegrity, job)
	}
	return pinned.ResolvedBound, nil
}

// inputSuspension proves a cancellation-only suspension from the persisted
// physical child closure. Reusable calls do not carry iteration_ancestors, so
// follow their admitted job/iteration identity as well as ordered item children.
// This is execution evidence, not permission to replay uncertain effects.
func (e *Executor) inputSuspension(ctx context.Context, child *Run, runErr error, req RunRequest) (bool, error) {
	if child == nil || child.Status == RunStatusSucceeded || (runErr != nil && !cancellationOnly(runErr)) {
		return false, nil
	}
	journal := externalInputJournal(e.Store)
	if journal == nil {
		return false, nil
	}
	origin := nativeString(req.Metadata, "origin_run_id")
	if origin == "" {
		origin = req.runID
	}
	gates, err := journal.Inputs(ctx, origin)
	if err != nil {
		return false, err
	}
	control, err := journal.InputControl(ctx, origin)
	if err != nil {
		return false, err
	}
	type gateKey struct {
		run, job, step string
		iteration      int
	}
	correlated := map[gateKey]ExternalInputGate{}
	byRun := map[string][]ExternalInputGate{}
	for _, gate := range gates {
		if gate.OriginID != origin || gate.Fingerprint != inputFingerprint(gate) {
			return false, fmt.Errorf("%w: retained input request changed", ErrActionIntegrity)
		}
		correlated[gateKey{gate.RunID, gate.JobID, gate.StepID, gate.Iteration}] = gate
		byRun[gate.RunID] = append(byRun[gate.RunID], gate)
	}
	found := false
	var restoredGates map[string]bool
	restored := false
	foundRestored := false
	seen := map[string]bool{}
	var visit func(string) (bool, error)
	visit = func(id string) (bool, error) {
		if seen[id] {
			return false, fmt.Errorf("%w: recursive suspended child", ErrActionIntegrity)
		}
		seen[id] = true
		run, snapshot, err := journal.Load(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		switch run.Status {
		case RunStatusSucceeded, RunStatusWaiting, RunStatusInterrupted:
		case RunStatusCanceled:
			if run.FailureClass != "canceled" && run.FailureClass != "" {
				return false, nil
			}
		case RunStatusNeedsAttention:
			// Older ordered wrappers escalated a safe descendant cancellation. Only
			// structural proof below can recover those observations; leaf errors cannot.
			if run.FailureClass == "restore_uncertainty" && req.RetryUncertain {
				proof, ok := journal.(interface {
					pendingInputRetryContinuation(context.Context, string) (map[string]bool, error)
				})
				if !ok {
					return false, nil
				}
				if !restored {
					restoredGates, err = proof.pendingInputRetryContinuation(ctx, origin)
					if err != nil {
						return false, err
					}
					restored = true
				}
				if len(restoredGates) == 0 {
					return false, nil
				}
			} else if run.FailureClass != "owner_loss" && run.FailureClass != "iteration_blocked" {
				return false, nil
			}
		default:
			return false, nil
		}
		workflow := snapshot.Definitions[run.WorkflowRef]
		if workflow == nil {
			return false, fmt.Errorf("%w: suspended child definition missing", ErrActionIntegrity)
		}
		// Index each declared step once. The same index validates committed
		// gates and retained observations, including implicit step IDs.
		steps := map[string]map[string]Step{}
		for jobID, definition := range workflow.Jobs {
			steps[jobID] = map[string]Step{}
			for _, step := range FlattenSteps(definition.Steps) {
				steps[jobID][step.ID] = step
			}
		}
		if run.FailureClass == "restore_uncertainty" {
			// Reusing this physical child must not turn an acknowledged restore
			// into replay of an unfinished ordinary effect, including one whose
			// enclosing job checkpoint was never committed.
			attempts, err := lifecycleAttempts(ctx, e.Store, run.ID)
			if err != nil {
				return false, err
			}
			type attemptKey struct {
				job, step string
				iteration int
			}
			latest := map[attemptKey]Attempt{}
			for _, a := range attempts {
				if a.RunID != run.ID {
					continue
				}
				key := attemptKey{a.JobID, a.StepID, a.Iteration}
				if prior, ok := latest[key]; !ok || a.Number >= prior.Number {
					latest[key] = a
				}
			}
			for _, a := range latest {
				if (a.Status == RunStatusSucceeded || a.Status == RunStatusSkipped) && !a.FinishedAt.IsZero() {
					continue
				}
				definition, declared := workflow.Jobs[a.JobID]
				if declared && definition.Uses != "" && a.Phase == "orchestration" {
					continue
				}
				step, declared := steps[a.JobID][a.StepID]
				gate, exists := correlated[gateKey{run.ID, a.JobID, a.StepID, a.Iteration}]
				if !declared || step.Uses != "input/wait" || !exists || !restoredGates[gate.ID] || a.Status != RunStatusWaiting {
					return false, nil
				}
			}
		}
		// A process may stop after the gate transaction and before publishing
		// any job result. The committed request is evidence of that input,
		// never evidence that preceding physical effects completed.
		for _, gate := range byRun[run.ID] {
			definition, ok := workflow.Jobs[gate.JobID]
			step, input := steps[gate.JobID][gate.StepID]
			limit, err := e.inputRepeatLimit(ctx, run.ID, nativeString(snapshot.Metadata, "iteration_logical_run_id"), gate.JobID, definition.Repeat)
			if err != nil {
				return false, err
			}
			if limit == 0 {
				return false, fmt.Errorf("%w: suspended repeat bound missing for %s", ErrActionIntegrity, gate.JobID)
			}
			validState := gate.State == "pending" || gate.State == "accepted" || gate.State == "consumed" || (gate.State == "canceled" && control.Canceled)
			if !ok || !input || step.Uses != "input/wait" || gate.Iteration < 1 || gate.Iteration > limit || gate.ID != actionHash([]any{run.ID, gate.JobID, gate.StepID, gate.Iteration}) || !validState {
				return false, nil
			}
			if _, observed := run.Jobs[gate.JobID]; !observed {
				inputs, err := resolveInputs(workflow.On.WorkflowCall, snapshot.Inputs, req.Secrets)
				if err != nil {
					return false, err
				}
				needs := map[string]JobExecution{}
				for _, dep := range definition.Needs {
					needs[dep] = run.Jobs[dep]
				}
				// Step completions are committed before a dependent gate is created,
				// even when no enclosing job checkpoint survived. Restore only this
				// physical job/iteration's latest completed declaration results.
				attempts, err := lifecycleAttempts(ctx, e.Store, run.ID)
				if err != nil {
					return false, err
				}
				latest := map[string]Attempt{}
				for _, attempt := range attempts {
					if attempt.RunID == run.ID && attempt.JobID == gate.JobID && attempt.Iteration == gate.Iteration {
						if previous, ok := latest[attempt.StepID]; !ok || attempt.Number >= previous.Number {
							latest[attempt.StepID] = attempt
						}
					}
				}
				completed := map[string]StepExecution{}
				for id, attempt := range latest {
					if _, declared := steps[gate.JobID][id]; declared && !attempt.FinishedAt.IsZero() && (attempt.Status == RunStatusSucceeded || attempt.Status == RunStatusFailed || attempt.Status == RunStatusSkipped) && attempt.Result.Status == attempt.Status {
						completed[id] = attempt.Result
					}
				}
				args, err := renderMap(step.With, expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: snapshot.Event, Needs: needs, Steps: completed, Metadata: snapshot.Metadata, Iteration: map[string]any{"number": gate.Iteration}})
				if err != nil {
					return false, err
				}
				raw, err := e.actionIdentityJSON(mustInputJSON(args))
				if err != nil {
					return false, err
				}
				if err := decodeJSONWithNumbers(raw, &args); err != nil {
					return false, err
				}
				expected := gate
				expected.Prompt, _ = args["prompt"].(string)
				expected.EvidenceID, _ = args["evidence-id"].(string)
				expected.Payload = nil
				if payload, ok := args["payload"]; ok {
					expected.Payload, err = actionJSON(payload)
					if err != nil {
						return false, err
					}
				}
				if expected.Prompt == "" || expected.EvidenceID == "" || inputFingerprint(expected) != gate.Fingerprint {
					return false, nil
				}
				found = true
				foundRestored = foundRestored || restoredGates[gate.ID]
			}
		}
		// Descendant admission is durable before the wrapper job result. Follow
		// only children that were actually admitted; never create a replacement.
		for jobID, definition := range workflow.Jobs {
			if _, observed := run.Jobs[jobID]; observed || definition.Uses == "" {
				continue
			}
			if definition.ForEach != nil {
				iterations := iterationJournal(e.Store)
				if iterations == nil {
					return false, nil
				}
				checkpoint, err := iterations.IterationRun(ctx, run.ID, nativeString(snapshot.Metadata, "iteration_logical_run_id"), jobID)
				if err != nil {
					return false, err
				}
				records, err := iterations.IterationAttempts(ctx, checkpoint, jobID)
				if err != nil {
					return false, err
				}
				latest := map[string]IterationItemResult{}
				for _, record := range records {
					latest[record.Key] = record
				}
				for _, record := range latest {
					safe, err := visit(record.ChildID)
					if err != nil || !safe {
						return false, err
					}
				}
				continue
			}
			limit, err := e.inputRepeatLimit(ctx, run.ID, nativeString(snapshot.Metadata, "iteration_logical_run_id"), jobID, definition.Repeat)
			if err != nil {
				return false, err
			}
			if limit == 0 {
				// No pin is valid only when the job admitted no physical child.
				_, _, err := loadReusableChild(ctx, journal, run.ID, jobID, 1)
				if err == nil {
					return false, fmt.Errorf("%w: suspended repeat bound missing for %s", ErrActionIntegrity, jobID)
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return false, err
				}
				continue
			}
			for number := 1; number <= limit; number++ {
				physical, _, err := loadReusableChild(ctx, journal, run.ID, jobID, number)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					return false, err
				}
				safe, err := visit(physical.ID)
				if err != nil || !safe {
					return false, err
				}
			}
		}
		for jobID, result := range run.Jobs {
			definition, ok := workflow.Jobs[jobID]
			if !ok {
				return false, fmt.Errorf("%w: suspended child job changed", ErrActionIntegrity)
			}
			switch result.Status {
			case RunStatusSucceeded, RunStatusSkipped, RunStatusWaiting, RunStatusInterrupted, RunStatusCanceled, RunStatusNeedsAttention:
			default:
				return false, nil
			}
			switch result.FailureClass {
			case "", "canceled", "iteration_blocked", "owner_loss", "needs_attention":
			default:
				return false, nil
			}
			if definition.ForEach != nil {
				if len(result.Items) == 0 && result.Status != RunStatusSucceeded && result.Status != RunStatusSkipped {
					return false, nil
				}
				for _, item := range result.Items {
					if item.Attempt == 0 && item.Status == "pending" {
						continue
					}
					if item.Status != "completed" && item.Status != "waiting" && item.Status != "interrupted" {
						return false, nil
					}
					safe, err := visit(item.ChildID)
					if err != nil || !safe {
						return false, err
					}
				}
				continue
			}
			if definition.Uses != "" {
				iterations := result.Iterations
				if len(iterations) == 0 {
					iterations = []JobIteration{{Number: 1, Status: result.Status}}
				}
				if result.ChildRunID != "" {
					last, _, err := loadReusableChild(ctx, journal, run.ID, jobID, iterations[len(iterations)-1].Number)
					if err != nil {
						return false, err
					}
					if result.ChildRunID != last.ID {
						return false, fmt.Errorf("%w: suspended reusable child changed", ErrActionIntegrity)
					}
				}
				for _, iteration := range iterations {
					if iteration.Status == RunStatusSkipped {
						continue
					}
					physical, _, err := loadReusableChild(ctx, journal, run.ID, jobID, iteration.Number)
					if errors.Is(err, sql.ErrNoRows) {
						return false, nil
					}
					if err != nil {
						return false, err
					}
					safe, err := visit(physical.ID)
					if err != nil || !safe {
						return false, err
					}
				}
				continue
			}
			if result.Status == RunStatusNeedsAttention || result.Status == RunStatusInterrupted || (result.Status == RunStatusCanceled && len(result.Steps) == 0) {
				return false, nil
			}
			iterations := result.Iterations
			if len(iterations) == 0 {
				iterations = []JobIteration{{Number: 1, Steps: result.Steps}}
			}
			for _, iteration := range iterations {
				for sid, step := range iteration.Steps {
					if step.Status == RunStatusSkipped {
						continue
					}
					definition, declared := steps[jobID][sid]
					if declared && isStepBlock(definition) && (step.Status == RunStatusSucceeded || step.Status == RunStatusWaiting || step.Status == RunStatusCanceled && step.FailureClass == "canceled") {
						continue // Structural observations have no independent effects; descendants are checked separately.
					}
					input := declared && definition.Uses == "input/wait"
					if !declared {
						return false, nil
					}
					if step.Status == RunStatusSucceeded && !input {
						continue
					}
					if !input || (step.Status != RunStatusSucceeded && step.Status != RunStatusWaiting && (step.Status != RunStatusCanceled || step.FailureClass != "canceled")) {
						return false, nil
					}
					gate, ok := correlated[gateKey{run.ID, jobID, sid, iteration.Number}]
					validState := gate.State == "pending" || gate.State == "accepted" || gate.State == "consumed" || (gate.State == "canceled" && control.Canceled)
					if !ok || gate.ID != actionHash([]any{run.ID, jobID, sid, iteration.Number}) || !validState {
						return false, nil
					}
					// Consumption can commit before cancellation prevents the next
					// step from starting. Its completed input checkpoint remains
					// durable continuation evidence, with no ordinary effect replay.
					if step.Status == RunStatusSucceeded && gate.State != "consumed" {
						return false, nil
					}
					found = true
					foundRestored = foundRestored || restoredGates[gate.ID]
				}
			}
		}
		return true, nil
	}
	safe, err := visit(child.ID)
	if err != nil || !safe || !found || restored && !foundRestored {
		return false, err
	}

	return true, nil
}
