package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
	"github.com/dk-code-factory/agent-workflow/pkg/operational"
)

// Adapters must classify provider failures explicitly. Arbitrary execution,
// storage, instruction, checkout, ownership and cleanup errors never skip items.
var ErrProviderFailure = errors.New("classified provider failure")
var ErrUsageExhausted = errors.New("provider usage exhausted")

var errIterationBlocked = errors.New("ordered iteration blocked")

func iterationChildID(parent, job, key string, attempt int) string {
	return actionHash([]any{parent, job, key, attempt})[:32]
}

func iterationItemsValue(items []IterationItemResult) []any {
	out := make([]any, 0, len(items))
	for _, r := range items {
		out = append(out, map[string]any{"key": r.Key, "number": r.Number, "attempt": r.Attempt, "child_id": r.ChildID, "status": r.Status, "outputs": r.Outputs, "failure_class": r.FailureClass, "error": r.Error, "jobs": jobsValue(r.Jobs)})
	}
	return out
}
func hasOrderedIteration(all map[string]*Workflow) bool {
	for _, w := range all {
		for _, j := range w.Jobs {
			if j.ForEach != nil {
				return true
			}
		}
	}
	return false
}
func iterationRetry(run *Run) bool {
	for _, job := range run.Jobs {
		if iterationRetry(&Run{Jobs: job.ChildJobs}) {
			return true
		}
		for _, item := range job.Items {
			if item.Status != "completed" || iterationRetry(&Run{Jobs: item.Jobs}) {
				return true
			}
		}
	}
	return false
}
func (e *Executor) iterationEvidence(ctx context.Context, req RunRequest) error {
	j := iterationJournal(e.Store)
	if j == nil {
		return fmt.Errorf("durable IterationJournal unavailable")
	}
	if err := j.CheckIteration(ctx); err != nil {
		// Cancellation stops verification without proving evidence drift.
		// Independent joined failures still retain the integrity guard below.
		if contextfailure.InterruptionOnly(err) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrActionIntegrity, err)
	}
	origin := nativeString(req.Metadata, "origin_run_id")
	if origin == "" {
		origin = req.runID
	}
	if e.Ready != nil {
		if err := e.Ready(ctx); err != nil {
			if contextfailure.InterruptionOnly(err) {
				return err
			}
			return fmt.Errorf("%w: %v", operational.ErrUnavailable, err)
		}
	}
	return e.validateActionRecovery(ctx, origin, Snapshot{ActionContracts: e.actionContracts})
}
func (e *Executor) iterationPlan(id string, job Job, inputs map[string]any, req RunRequest, needs map[string]JobExecution, all map[string]*Workflow) (IterationPlan, error) {
	ec := expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Needs: needs, Metadata: req.Metadata}
	raw := job.ForEach.Items
	if text, ok := raw.(string); ok {
		var err error
		raw, err = renderString(text, ec)
		if err != nil {
			return IterationPlan{}, err
		}
	}
	// Normalize Go callers' slices/maps and YAML numbers to JSON data without
	// interpreting strings inside the returned payload as expression source.
	b, err := actionJSON(raw)
	if err != nil {
		return IterationPlan{}, err
	}
	var items []any
	if string(b) == "null" {
		return IterationPlan{}, fmt.Errorf("for-each.items must return an array")
	}
	if err = decodeJSONWithNumbers(b, &items); err != nil {
		return IterationPlan{}, fmt.Errorf("for-each.items must return an array: %w", err)
	}
	concurrency := 1
	if job.ForEach.Concurrency != nil {
		concurrency = *job.ForEach.Concurrency
	}
	if job.ForEach.ConcurrencyExpression != "" {
		var err error
		concurrency, err = resolveInteger(job.ForEach.ConcurrencyExpression, ec, 1, int(^uint(0)>>1))
		if err != nil {
			return IterationPlan{}, fmt.Errorf("for-each.concurrency: %w", err)
		}
	}
	p := IterationPlan{RunID: req.runID, JobID: id, Items: []IterationPlanItem{}}
	if job.ForEach.ConcurrencyExpression != "" {
		p.ResolvedBound = concurrency
	}
	seen := map[string]bool{}
	for i, item := range items {
		ec.Item = item
		ec.Iteration = map[string]any{"number": i + 1}
		expr := strings.TrimSpace(job.ForEach.Key)
		if wholeExpression(expr) {
			expr = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "${{"), "}}"))
		}
		keyValue, err := evalExpression(expr, ec)
		if err != nil {
			return p, err
		}
		key, ok := keyValue.(string)
		if !ok || strings.TrimSpace(key) == "" || seen[key] {
			return p, fmt.Errorf("for-each item %d: missing, non-string or duplicate key %q", i+1, key)
		}
		seen[key] = true
		ec.Iteration["key"] = key
		args, err := renderMap(job.With, ec)
		if err != nil {
			return p, err
		}
		secrets, err := callSecrets(job.Secrets, req.Secrets, ec)
		if err != nil {
			return p, err
		}
		ref, _ := CanonicalLocalRef(job.Uses)
		args, err = resolveInputs(all[ref].On.WorkflowCall, args, secrets)
		if err != nil {
			return p, err
		}
		p.Items = append(p.Items, IterationPlanItem{Key: key, Number: i + 1, Item: item, Inputs: args})
	}
	contracts := req.actionContracts
	if len(contracts) == 0 {
		contracts = nil
	}
	event := req.Event
	if len(event) == 0 {
		event = nil
	}
	metadata, _ := cloneJSONValue(req.Metadata).(map[string]any)
	delete(metadata, "iteration_ancestors")
	p.Fingerprint = actionHash([]any{p.Items, job, all, contracts, e.Roles, event, metadata, req.Execution})
	if p.ResolvedBound != 0 {
		p.Fingerprint = actionHash([]any{p.Fingerprint, p.ResolvedBound})
	}
	// Identity data must be persisted exactly, never with substituted secrets.
	b, err = actionJSON(p)
	if err == nil {
		_, err = e.actionIdentityJSON(b)
	}
	return p, err
}
func callSecrets(spec any, parent map[string]string, ec expressionContext) (map[string]string, error) {
	out := map[string]string{}
	switch m := spec.(type) {
	case nil:
	case string:
		if m != "inherit" {
			return nil, fmt.Errorf("secrets must be inherit or a mapping")
		}
		return parent, nil
	case map[string]any:
		for key, v := range m {
			value, err := renderValue(v, ec)
			if err != nil {
				return nil, err
			}
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("secret %s must be a string", key)
			}
			out[key] = text
		}
	default:
		return nil, fmt.Errorf("secrets must be inherit or a mapping")
	}
	return out, nil
}
func (e *Executor) executeIteration(ctx context.Context, id string, job Job, inputs map[string]any, req RunRequest, needs map[string]JobExecution, all map[string]*Workflow, slots chan struct{}, depth int) JobExecution {
	out := JobExecution{ID: id, Status: RunStatusSucceeded, Outputs: map[string]any{}}
	finish := func() JobExecution {
		completed := 0
		blocked := false
		for _, item := range out.Items {
			if item.Status == "completed" {
				completed++
			}
			if item.Status != "completed" && item.Status != "exhausted" {
				blocked = true
			}
		}
		out.Complete = completed > 0 && !blocked && out.Status != RunStatusNeedsAttention && out.Status != RunStatusCanceled
		out.Outputs = map[string]any{"items": iterationItemsValue(out.Items), "complete": out.Complete}
		return out
	}
	fail := func(err error) JobExecution {
		if onlyError(err, ErrExternalInputCanceled) {
			out.Status = RunStatusInterrupted
			return finish()
		}
		out.Status = RunStatusNeedsAttention
		out.Error = err.Error()
		out.FailureClass = classifyFailure(err)
		return finish()
	}
	ec := expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Needs: needs}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := e.checkEffectAdmission(ctx, req.runID); err != nil {
		return fail(err)
	}
	for dep, r := range needs {
		if r.Status == RunStatusNeedsAttention || (job.If == "" && r.Status != RunStatusSucceeded && !(r.Status == RunStatusFailed && allMustJob(all, req.Ref, dep).ContinueOnError)) {
			out.Status = RunStatusSkipped
			return finish()
		}
	}
	allowed, err := evalIf(job.If, ec)
	if err != nil {
		return fail(err)
	}
	if !allowed {
		out.Status = RunStatusSkipped
		return finish()
	}
	journal := iterationJournal(e.Store)
	if journal == nil {
		return fail(fmt.Errorf("durable IterationJournal unavailable"))
	}
	checkpoint, err := journal.IterationRun(ctx, req.runID, nativeString(req.Metadata, "iteration_logical_run_id"), id)
	if err != nil {
		return fail(err)
	}
	planReq := req
	planReq.runID = checkpoint
	p, err := e.iterationPlan(id, job, inputs, planReq, needs, all)
	if err != nil {
		return fail(err)
	}
	if err = journal.PinIteration(ctx, p); err != nil {
		return fail(err)
	}
	records, err := journal.IterationAttempts(ctx, p.RunID, id)
	if err != nil {
		return fail(err)
	}
	latest := map[string]IterationItemResult{}
	for _, r := range records {
		latest[r.Key] = r
	}
	out.Items = make([]IterationItemResult, len(p.Items))
	for i, item := range p.Items {
		out.Items[i] = IterationItemResult{PlanFingerprint: p.Fingerprint, Key: item.Key, Number: item.Number, Status: "pending"}
		if old, ok := latest[item.Key]; ok {
			out.Items[i] = old
		}
	}
	// The controller itself never acquires an execution slot. Child command and
	// provider work shares slots; Go action dispatch acquires no lease. Retained
	// validation hooks can also run within a leased execution phase.
	concurrency := 1
	if job.ForEach.Concurrency != nil {
		concurrency = *job.ForEach.Concurrency
	}
	if p.ResolvedBound != 0 {
		concurrency = p.ResolvedBound
	}
	if concurrency < 1 {
		return fail(fmt.Errorf("for-each.concurrency must be a positive integer"))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type completion struct {
		index  int
		result JobExecution
	}
	if concurrency > len(p.Items) {
		concurrency = len(p.Items)
	}
	done := make(chan completion, concurrency)
	next, active := 0, 0
	var stopMu sync.Mutex
	var blocking *JobExecution
	stop := func(r JobExecution) {
		stopMu.Lock()
		// Preserve a genuine sibling failure even when a suspension or its
		// cancellation was observed first. Cancellation alone cannot hide it.
		if blocking == nil || (r.Status == RunStatusNeedsAttention && r.FailureClass != "canceled" && (blocking.Status != RunStatusNeedsAttention || blocking.FailureClass == "canceled")) {
			blocking = &r
		}
		stopMu.Unlock()
		cancel()
	}
	for next < len(p.Items) || active > 0 {
		for ctx.Err() == nil && next < len(p.Items) && active < concurrency {
			i := next
			next++
			active++
			previous, exists := latest[p.Items[i].Key]
			go func() {
				result := e.executeIterationItem(ctx, id, job, inputs, req, needs, all, slots, depth, journal, p, p.Items[i], previous, exists)
				if result.Status == RunStatusNeedsAttention || result.Status == RunStatusInterrupted || result.Status == RunStatusWaiting {
					stop(result)
				}
				done <- completion{i, result}
			}()
		}
		if active == 0 {
			break
		}
		completed := <-done
		active--
		r := completed.result
		out.Items[completed.index] = r.Items[0]
		switch r.Status {
		case RunStatusFailed:
			out.Status = RunStatusFailed
			out.Error, out.FailureClass = r.Error, r.FailureClass
		}
	}
	if blocking != nil {
		// A later gate or its sibling cancellation must not erase an earlier
		// item failure. A genuine unsafe blocker still takes precedence.
		if out.Status != RunStatusFailed || blocking.Status == RunStatusNeedsAttention && blocking.FailureClass != "canceled" {
			out.Status, out.Error, out.FailureClass = blocking.Status, blocking.Error, blocking.FailureClass
		}
	} else if err := ctx.Err(); err != nil {
		return fail(err)
	}

	return finish()
}

// executeIterationItem retains the serial path's recovery and effect guards.
// Only the coordinator writes the aggregate; workers own independent outcomes.
func (e *Executor) executeIterationItem(ctx context.Context, id string, job Job, inputs map[string]any, req RunRequest, needs map[string]JobExecution, all map[string]*Workflow, slots chan struct{}, depth int, journal IterationJournal, p IterationPlan, item IterationPlanItem, previous IterationItemResult, exists bool) JobExecution {
	out := JobExecution{ID: id, Status: RunStatusSucceeded, Items: []IterationItemResult{{PlanFingerprint: p.Fingerprint, Key: item.Key, Number: item.Number, Status: "pending"}}}
	if exists {
		out.Items[0] = previous
	}
	finish := func() JobExecution { return out }
	fail := func(err error) JobExecution {
		if onlyError(err, ErrExternalInputCanceled) {
			out.Status = RunStatusInterrupted
			return out
		}
		out.Status = RunStatusNeedsAttention
		out.Error = err.Error()
		out.FailureClass = classifyFailure(err)
		return out
	}
	ec := expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Needs: needs}
	var err error
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	if err = e.checkEffectAdmission(ctx, req.runID); err != nil {
		return fail(err)
	}
	if err = e.iterationEvidence(ctx, req); err != nil {
		return fail(err)
	}
	last := previous
	if exists && last.Status == "completed" {
		out.Items[0] = last
		return finish()
	}
	var waitingChild *Run
	// Recover a child's durable terminal record after a lost item checkpoint.
	if exists {
		child, childSnap, loadErr := journal.Load(ctx, last.ChildID)
		// A canceled child can have committed its gate before publishing a
		// waiting result. Reuse that physical attempt only for a pure
		// interruption; genuine failures still take the retry guard below.
		if loadErr == nil && child.Status != RunStatusSucceeded && (last.Status == "pending" || last.Status == "waiting" || last.Status == "interrupted") {
			waiting, waitErr := e.inputSuspension(ctx, child, nil, req)
			if waitErr != nil {
				return fail(waitErr)
			}
			if !waiting && child.Status == RunStatusWaiting {
				waiting = true
			}
			if waiting {
				waitingChild = child
				resetIterationDependents(waitingChild, all)
			}
		}
		if loadErr == nil && child.Status != RunStatusSucceeded && len(child.Jobs) == len(all[child.WorkflowRef].Jobs) {
			allSucceeded := true
			for _, job := range child.Jobs {
				if job.Status != RunStatusSucceeded {
					allSucceeded = false
				}
			}
			if allSucceeded {
				childSecrets, secretErr := callSecrets(job.Secrets, req.Secrets, expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Needs: needs, Item: item.Item, Iteration: map[string]any{"number": item.Number, "key": item.Key}})
				if secretErr != nil {
					return fail(secretErr)
				}
				child, loadErr = e.execute(ctx, child.WorkflowRef, RunRequest{callerDeadline: req.callerDeadline, NativePlan: req.NativePlan, nativePlanBinding: childSnap.NativePlan, credentialAliases: forwardCredentialAliases(job.Secrets, req.credentialAliases), Ref: child.WorkflowRef, runID: child.ID, Inputs: childSnap.Inputs, Secrets: childSecrets, SecretRefs: req.SecretRefs, Metadata: childSnap.Metadata, Event: req.Event, Execution: req.Execution, actionContracts: req.actionContracts, RetryUncertain: req.RetryUncertain, ordered: true}, all, slots, depth+1, child)
			}
		}
		if loadErr == nil && child.Status == RunStatusSucceeded && !iterationRetry(child) {
			last.Status = "completed"
			last.Outputs = child.Outputs
			last.Jobs = child.Jobs
			last.Error = ""
			last.FailureClass = ""
			if err = e.appendIteration(ctx, journal, p.RunID, id, &last); err != nil {
				return fail(err)
			}
			out.Items[0] = last
			return finish()
		}
		if loadErr != nil && !errors.Is(loadErr, sql.ErrNoRows) {
			return fail(loadErr)
		}
		// Preserve the old uncertain observation before allocating a new child.
		if previous.Status == "pending" && waitingChild == nil {
			last.Status = "interrupted"
			last.FailureClass = "owner_loss"
			last.Error = "child completion was not committed"
			if err = e.appendIteration(ctx, journal, p.RunID, id, &last); err != nil {
				return fail(err)
			}
		}
	}
	if exists && waitingChild == nil {
		if err = e.guardIterationRetry(ctx, last, req); err != nil {
			out.Items[0] = last
			return fail(err)
		}
	}
	r := IterationItemResult{PlanFingerprint: p.Fingerprint, Key: item.Key, Number: item.Number, Attempt: last.Attempt + 1, Status: "pending"}
	r.ChildID = iterationChildID(p.RunID, id, item.Key, r.Attempt)
	if waitingChild != nil {
		r = last
	} else {
		if err = e.appendIteration(ctx, journal, p.RunID, id, &r); err != nil {
			return fail(err)
		}
	}
	out.Items[0] = r
	ec.Item = item.Item
	ec.Iteration = map[string]any{"key": item.Key, "number": item.Number}
	secrets, err := callSecrets(job.Secrets, req.Secrets, ec)
	if err != nil {
		return fail(err)
	}
	ref, _ := CanonicalLocalRef(job.Uses)
	metadata, _ := cloneJSONValue(req.Metadata).(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
	}
	ancestors, _ := metadata["iteration_ancestors"].([]any)
	metadata["iteration_ancestors"] = append(ancestors, r.ChildID)
	logical := nativeString(req.Metadata, "iteration_logical_run_id")
	if logical == "" {
		logical = req.runID
	}
	metadata["iteration_logical_run_id"] = actionHash([]any{logical, id, item.Key})
	childReq := RunRequest{callerDeadline: req.callerDeadline, NativePlan: req.NativePlan, nativePlanBinding: nativePlanChildBinding(req.nativePlanBinding), credentialAliases: forwardCredentialAliases(job.Secrets, req.credentialAliases), Ref: ref, Inputs: item.Inputs, Secrets: secrets, SecretRefs: req.SecretRefs, Event: req.Event, Metadata: metadata, Execution: req.Execution, actionContracts: req.actionContracts, RetryUncertain: req.RetryUncertain, runID: r.ChildID, ordered: true}
	if waitingChild != nil {
		_, retained, err := journal.Load(ctx, waitingChild.ID)
		if err != nil {
			return fail(err)
		}
		childReq.nativePlanBinding = retained.NativePlan
	}
	child, childErr := e.execute(ctx, ref, childReq, all, slots, depth+1, waitingChild)
	r.Status = "completed"

	if child != nil {
		r.Outputs = child.Outputs
		r.Jobs = child.Jobs
		r.FailureClass = child.FailureClass
		r.Error = child.Error
	}
	// Safe gate suspensions remain nonterminal observations. Reserving a
	// terminal interrupted result here would prevent a later pause of this
	// same child/attempt from recording its next durable question.
	suspended, proofErr := e.inputSuspension(context.WithoutCancel(ctx), child, childErr, req)
	if proofErr != nil {
		return fail(errors.Join(childErr, proofErr))
	}
	suspended = suspended && child.Status != RunStatusWaiting
	if suspended || (childErr == nil && child != nil && child.Status == RunStatusWaiting) {
		r.Status = "waiting"
		r.Error = ""
		r.FailureClass = ""
		if err = e.appendIteration(ctx, journal, p.RunID, id, &r); err != nil {
			return fail(err)
		}
		out.Items[0] = r
		out.Status = RunStatusWaiting
		if suspended {
			out.Status = RunStatusInterrupted
		}
		return finish()
	}
	if child != nil && iterationRetry(child) && childErr == nil {
		r.Status = "exhausted"
		r.FailureClass = "usage_exhausted"
		r.Error = "nested iteration contains exhausted skips"
	}
	if childErr == nil && child != nil && iterationRetry(child) {
		switch nestedIterationOutcome(child.Jobs) {
		case "provider_failure":
			childErr = fmt.Errorf("%w: nested iteration contains unresolved provider failures", ErrProviderFailure)
		case "interrupted", "pending":
			childErr = fmt.Errorf("%w: nested iteration is unfinished", errIterationBlocked)
		}
	}
	stop := false
	if childErr != nil {
		r.Error = childErr.Error()
		r.FailureClass = classifyFailure(childErr)
		// Provider/usage skips cannot admit another item after an
		// acknowledged Cancel while the owner context is still healthy.
		canceled := false
		if input := externalInputJournal(e.Store); input != nil && (r.FailureClass == "provider_failure" || r.FailureClass == "usage_exhausted") {
			origin := nativeString(req.Metadata, "origin_run_id")
			if origin == "" {
				origin = req.runID
			}
			control, controlErr := input.InputControl(context.WithoutCancel(ctx), origin)
			if controlErr != nil {
				return fail(errors.Join(childErr, controlErr))
			}
			canceled = control.Canceled
		}
		switch {
		case canceled:
			r.Status = "interrupted"
			stop = true
		case child != nil && child.Status == RunStatusNeedsAttention:
			r.Status = "interrupted"
			stop = true
		case ctx.Err() != nil:
			r.Status = "interrupted"
			stop = true
		case r.FailureClass == "usage_exhausted":
			r.Status = "exhausted"
		case r.FailureClass == "provider_failure":
			r.Status = "provider_failure"
			out.Status = RunStatusFailed
			out.FailureClass = r.FailureClass
			out.Error = r.Error
		default:
			r.Status = "interrupted"
			stop = true
		}
	}
	if err = e.appendIteration(ctx, journal, p.RunID, id, &r); err != nil {
		return fail(errors.Join(childErr, err))
	}
	out.Items[0] = r
	if stop {
		return fail(childErr)
	}
	return finish()
}

func (e *Executor) appendIteration(ctx context.Context, j IterationJournal, run, job string, r *IterationItemResult) error {
	r.Error = Redact(r.Error, e.redactionValues)
	r.Outputs, _ = redactValue(r.Outputs, e.redactionValues).(map[string]any)
	if r.Jobs != nil {
		r.Jobs = redactRun(&Run{Jobs: r.Jobs}, e.redactionValues).Jobs
	}
	r.Fingerprint = iterationResultHash(*r)
	return j.AppendIteration(context.WithoutCancel(ctx), run, job, *r)
}

// Fresh physical children cannot silently replay prior mutations. Read-only
// attempts can be retried after the usual uncertainty acknowledgement. Mutation
// reconciliation must prove completion or no effect before a fresh child is safe.
func (e *Executor) guardIterationRetry(ctx context.Context, last IterationItemResult, req RunRequest) error {
	j := actionJournal(e.Store)
	if j != nil {
		origin := nativeString(req.Metadata, "origin_run_id")
		records, err := j.ActionAttempts(ctx, origin)
		if err != nil {
			return err
		}
		latest := map[string]ActionAttempt{}
		for _, r := range records {
			latest[r.Context.OperationKey] = r
		}
		for _, r := range latest {
			// Descendants share the origin; identify ancestry from their admitted metadata.
			if r.Context.RunID != last.ChildID {
				_, snap, err := j.Load(ctx, r.Context.RunID)
				if err != nil {
					return err
				}
				ancestors, _ := snap.Metadata["iteration_ancestors"].([]any)
				found := false
				for _, a := range ancestors {
					if a == last.ChildID {
						found = true
					}
				}
				if !found {
					continue
				}
			}
			if r.Contract.Effect != ActionExternalMutation {
				continue
			}
			if r.State == "no_effect" {
				continue
			}
			if r.State != "completed" {
				generation := r.Context.Generation
				if fence, ok := ctx.Value(fenceKey{}).(executionFence); ok {
					generation = fence.generation
				}
				if _, err = e.reconcileAction(ctx, j, &r, generation); err != nil {
					if contextfailure.InterruptionOnly(err) {
						return err
					}
					err = fmt.Errorf("%w: %v", ErrActionIntegrity, err)

					return err
				}
				if r.State == "no_effect" {
					continue
				}
			}
			// Completed mutations are reused by stable logical operation identity
			// inside the fresh physical child; changed inputs still block replay.
		}
	}
	if !req.RetryUncertain {
		return fmt.Errorf("explicit --retry-uncertain is required for item %s", last.Key)
	}
	return nil
}

// Invalidate every dependent aggregate when an item will be retried. Completed
// effect inputs are checked again by the step/action journals before replay.
func resetIterationDependents(run *Run, all map[string]*Workflow) {
	w := all[run.WorkflowRef]
	if w == nil {
		return
	}
	dirty := map[string]bool{}
	for id, j := range w.Jobs {
		r, ok := run.Jobs[id]
		if !ok || r.Status != RunStatusSucceeded || (j.ForEach != nil && itemsIncomplete(r.Items)) || iterationRetry(&Run{Jobs: r.ChildJobs}) {
			dirty[id] = true
		}
	}
	order, _ := topoJobs(w.Jobs)
	for _, id := range order {
		for _, dep := range w.Jobs[id].Needs {
			if dirty[dep] {
				dirty[id] = true
			}
		}
		if dirty[id] {
			delete(run.Jobs, id)
		}
	}
}
func itemsIncomplete(items []IterationItemResult) bool {
	for _, r := range items {
		if r.Status != "completed" {
			return true
		}
	}
	return false
}

func (e *Executor) beginIterationStep(ctx context.Context, j Journal, step Step, ec expressionContext, retry bool) (Attempt, bool, error) {
	// Rendering once treats referenced item values as data, even when they contain
	// expression delimiters. Only fields used by dispatch enter this fingerprint.
	source := map[string]any{"uses": step.Uses, "with": step.With, "run": step.Run, "shell": step.Shell, "working-directory": step.WorkingDirectory, "timeout": step.Timeout}
	argv := make([]any, len(step.Argv))
	for i, arg := range step.Argv {
		argv[i] = arg
	}
	source["argv"] = argv
	rendered, err := renderMap(source, ec)
	if err != nil {
		if !hasLifecycle(step) {
			return Attempt{}, false, err
		}
		// A rendering failure has no task effect, but its handlers still need
		// fingerprinted admission. Keep failed expressions distinct from values
		// and bind the source plus every independently renderable argument.
		rendered = map[string]any{"unrendered_source": source, "argument_results": iterationArgumentResults(source, ec)}
	}
	if step.Skill != nil && step.Skill.Occurrence != "" {
		rendered["skill_invocation"] = step.Skill
	}
	fingerprint := actionHash(rendered)
	input := iterationJournal(e.Store)
	if input == nil {
		return Attempt{}, false, fmt.Errorf("ordered iteration requires durable IterationJournal")
	}
	return input.BeginInput(ctx, ec.RunID, ec.JobID, step.ID, ec.IterationNumber, retry, fingerprint, strings.HasPrefix(step.Uses, "agent/"), nativeString(ec.Metadata, "iteration_logical_run_id"))
}

func iterationArgumentResults(value any, ec expressionContext) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = iterationArgumentResults(item, ec)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = iterationArgumentResults(item, ec)
		}
		return out
	default:
		rendered, err := renderValue(value, ec)
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		return map[string]any{"value": rendered}
	}
}

func jobsValue(jobs map[string]JobExecution) map[string]any {
	b, _ := json.Marshal(jobs)
	var v map[string]any
	_ = decodeJSONWithNumbers(b, &v)
	return v
}

// Validate the journal even when all jobs would otherwise take a success
// shortcut. Traverse physical children so nested plans and result fingerprints
// receive the same checks as a top-level iteration.
func (e *Executor) validateIterationRecovery(ctx context.Context, run *Run, snap Snapshot, secrets map[string]string) error {
	if !hasOrderedIteration(snap.Definitions) && !hasExpressionRepeat(snap.Definitions) {
		return nil
	}
	j := iterationJournal(e.Store)
	if j == nil {
		return fmt.Errorf("durable IterationJournal unavailable")
	}
	seen := map[string]bool{}
	var visit func(*Run, Snapshot, map[string]string) error
	visit = func(r *Run, s Snapshot, credentials map[string]string) error {
		if seen[r.ID] {
			return nil
		}
		seen[r.ID] = true
		if s.NativePlan != nil {
			hashes, err := nativeSnapshotHashes(s.Definitions)
			if s.Package != nil && s.Package.Dispatch != nil {
				hashes[DispatchSnapshotHashKey] = actionHash(s.Package)
			}
			if err != nil || !JSONValuesEqual(hashes, s.Hashes) {
				return fmt.Errorf("%w: native snapshot hash mismatch", ErrActionIntegrity)
			}
		} else {
			for ref, w := range s.Definitions {
				if actionHash(w) != s.Hashes[ref] {
					return fmt.Errorf("%w: snapshot hash mismatch for %s", ErrActionIntegrity, ref)
				}
			}
		}
		w := s.Definitions[r.WorkflowRef]
		if w == nil {
			return fmt.Errorf("%w: missing child definition", ErrActionIntegrity)
		}
		inputs, err := resolveInputs(w.On.WorkflowCall, s.Inputs, credentials)
		if err != nil {
			return err
		}
		req := RunRequest{Ref: r.WorkflowRef, runID: r.ID, Inputs: inputs, Secrets: credentials, Event: s.Event, Metadata: s.Metadata, actionContracts: s.ActionContracts, Execution: s.Execution}
		for id, job := range w.Jobs {
			needs := map[string]JobExecution{}
			for _, dep := range job.Needs {
				if result, ok := r.Jobs[dep]; ok {
					needs[dep] = result
				}
			}
			ec := expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: credentials, Event: s.Event, Needs: needs}
			if job.Repeat != nil && job.Repeat.MaxAttemptsExpression != "" {
				checkpoint, err := j.IterationRun(ctx, r.ID, nativeString(s.Metadata, "iteration_logical_run_id"), "$repeat/"+id)
				if err != nil {
					return err
				}
				pinned, err := j.IterationPlan(ctx, checkpoint, "$repeat/"+id)
				if err == nil {
					bound, resolveErr := resolveInteger(job.Repeat.MaxAttemptsExpression, ec, 1, 100)
					if resolveErr != nil {
						return resolveErr
					}
					if actionHash(pinned) != actionHash(repeatBoundPlan(checkpoint, "$repeat/"+id, job.Repeat, bound)) {
						return fmt.Errorf("%w: retained repeat bound changed for %s", ErrActionIntegrity, id)
					}
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				} else if result := r.Jobs[id]; result.Status == RunStatusSucceeded || len(result.Steps) > 0 || result.ChildRunID != "" {
					return fmt.Errorf("%w: retained repeat bound missing for %s", ErrActionIntegrity, id)
				}
			}
			if job.ForEach != nil {
				checkpoint, err := j.IterationRun(ctx, r.ID, nativeString(s.Metadata, "iteration_logical_run_id"), id)
				if err != nil {
					return err
				}
				planReq := req
				planReq.runID = checkpoint
				plan, err := j.IterationPlan(ctx, checkpoint, id)
				if errors.Is(err, sql.ErrNoRows) {
					if len(r.Jobs[id].Items) > 0 {
						return fmt.Errorf("%w: iteration plan missing", ErrActionIntegrity)
					}
					continue
				}
				if err != nil {
					return err
				}
				// A changed dependency can legitimately change a pending job's list. It
				// will be rejected against the pinned plan at dispatch, before any effect.
				if len(needs) == len(job.Needs) {
					expected, err := e.iterationPlan(id, job, inputs, planReq, needs, s.Definitions)
					if err != nil {
						return err
					}
					if actionHash(plan) != actionHash(expected) {
						return fmt.Errorf("%w: retained ordered plan changed for %s", ErrActionIntegrity, id)
					}
				}
				records, err := j.IterationAttempts(ctx, checkpoint, id)
				if err != nil {
					return err
				}
				for _, record := range records {
					if record.Fingerprint != iterationResultHash(record) || record.PlanFingerprint != plan.Fingerprint || record.Number < 1 || record.Number > len(plan.Items) || record.Key != plan.Items[record.Number-1].Key || record.ChildID != iterationChildID(checkpoint, id, record.Key, record.Attempt) {
						return fmt.Errorf("%w: retained iteration identity changed", ErrActionIntegrity)
					}
					child, childSnap, err := j.Load(ctx, record.ChildID)
					// Cancellation can follow item admission but precede child
					// admission. Keep that empty, exactly bound historical attempt
					// recoverable; dispatch still requires guardIterationRetry.
					notAdmitted := record.Status == "pending" || record.Status == "interrupted" && len(record.Jobs) == 0 && len(record.Outputs) == 0 && (record.FailureClass == "canceled" && record.Error == context.Canceled.Error() ||
						record.FailureClass == "timeout" && record.Error == context.DeadlineExceeded.Error() ||
						record.FailureClass == "owner_loss" && record.Error == "child completion was not committed")
					if errors.Is(err, sql.ErrNoRows) && notAdmitted {
						continue
					}
					if err != nil {
						return err
					}
					if record.Status == "completed" && (child.Status != RunStatusSucceeded || actionHash(child.Outputs) != actionHash(record.Outputs) || actionHash(child.Jobs) != actionHash(record.Jobs)) {
						return fmt.Errorf("%w: completed child result changed", ErrActionIntegrity)
					}
					ec.Item = plan.Items[record.Number-1].Item
					ec.Iteration = map[string]any{"number": record.Number, "key": record.Key}
					childSecrets, err := callSecrets(job.Secrets, credentials, ec)
					if err != nil {
						return err
					}
					if err = visit(child, childSnap, childSecrets); err != nil {
						return err
					}
				}
			} else if job.Uses != "" {
				for _, iteration := range r.Jobs[id].Iterations {
					child, childSnap, err := loadReusableChild(ctx, j, r.ID, id, iteration.Number)
					result := r.Jobs[id]
					// A terminal failure can occur while rendering the call, before
					// child admission. Returned children always retain ChildRunID.
					failedBeforeAdmission := iteration.Status == RunStatusFailed && result.Status == RunStatusFailed &&
						len(result.ChildJobs) == 0 && len(result.Outputs) == 0 && len(result.Steps) == 0 && len(iteration.Outputs) == 0
					notAdmitted := (iteration.Status == RunStatusCanceled || iteration.Status == RunStatusInterrupted || failedBeforeAdmission) && iteration.Number == len(result.Iterations) && result.ChildRunID == "" && len(iteration.Steps) == 0
					if errors.Is(err, sql.ErrNoRows) && (iteration.Status == RunStatusSkipped || notAdmitted) {
						continue
					}
					if err != nil {
						return fmt.Errorf("recover reusable %s/%s iteration %d (%s): %w", r.ID, id, iteration.Number, iteration.Status, err)
					}
					ec.Iteration = map[string]any{"number": iteration.Number}
					childSecrets, err := callSecrets(job.Secrets, credentials, ec)
					if err != nil {
						return err
					}
					if err = visit(child, childSnap, childSecrets); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return visit(run, snap, secrets)
}

func nestedIterationOutcome(jobs map[string]JobExecution) string {
	severity := map[string]int{"": 0, "completed": 0, "exhausted": 1, "provider_failure": 2, "pending": 3, "interrupted": 4, "waiting": 5}
	outcome := ""
	retain := func(value string) {
		if severity[value] > severity[outcome] {
			outcome = value
		}
	}
	for _, job := range jobs {
		retain(nestedIterationOutcome(job.ChildJobs))
		for _, item := range job.Items {
			retain(item.Status)
			retain(nestedIterationOutcome(item.Jobs))
		}
	}
	return outcome
}
