package workflows

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/operational"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

const (
	maxReusableWorkflowDepth = 200
	// Admission must fit the entry workflow plus a full-depth call chain.
	maxWorkflowDefinitions = maxReusableWorkflowDepth + 1

	RunStatusRunning   = "running"
	RunStatusSucceeded = "succeeded"
	RunStatusFailed    = "failed"
	RunStatusSkipped   = "skipped"
	RunStatusCanceled  = "canceled"
)

type Run struct {
	NativePlanSHA string                  `json:"native_plan_sha,omitempty"`
	Usage         *UsageSummary           `json:"normalized_usage,omitempty"`
	Generation    int64                   `json:"execution_generation,omitempty"`
	Owner         string                  `json:"-"`
	FailureClass  string                  `json:"failure_class,omitempty"`
	OriginID      string                  `json:"origin_run_id,omitempty"`
	Version       int                     `json:"version,omitempty"`
	ID            string                  `json:"id"`
	WorkflowRef   string                  `json:"workflow_ref"`
	Status        string                  `json:"status"`
	StartedAt     time.Time               `json:"started_at"`
	FinishedAt    time.Time               `json:"finished_at,omitempty"`
	Jobs          map[string]JobExecution `json:"jobs"`
	Outputs       map[string]any          `json:"outputs,omitempty"`
	Error         string                  `json:"error,omitempty"`
}

type RunStore interface {
	Save(context.Context, *Run) error
}

type Executor struct {
	nativePlan                 *NativePlanExecution
	nativePlanText             *nativeBoundSkillText
	ResolveSkillPackage        func(context.Context, SkillPackageReference) (*SkillSource, error)
	Boundary                   ExecutionBoundary
	ContainerGuardianDirectory string
	bundleOrigin               string
	executionFingerprint       string
	runSecrets                 map[string]string
	Workers                    *WorkerManager

	// BeforeFinalize retains execution ownership until supervised workers stop.
	BeforeFinalize   func(context.Context, string) error
	Capacity         *Capacity
	BindTools        ToolBinder
	CommandExecution runtimeexec.Policy
	Ready            func(context.Context) error

	redactionValues    map[string]string
	Actions            ActionRunner
	ApplicationActions *ActionRegistry
	applicationActions map[string]*registeredAction
	actionContracts    map[string]ActionContract
	ActionFactory      func(json.RawMessage) (ActionRunner, error)
	DefinitionRoot     string
	packageBinding     *PackageBinding
	packageFiles       map[string]AssetInput
	WorkspaceDir       string
	DefinitionsDir     string
	Agents             AgentRunner
	Store              RunStore
	MaxParallel        int
	Roles              json.RawMessage
	RoleRunner         func(json.RawMessage) (AgentRunner, error)
	Slots              chan struct{}
}

type RunRequest struct {
	callerDeadline    *CallerDeadline
	NativePlan        *NativePlanExecution
	nativePlanBinding *NativePlanBinding
	nativeSkillText   *nativePlanSkillTextContext
	reusable          *reusableInvocation
	SkillSources      map[string]*SkillSource
	skillInputs       map[string]string
	Package           *PackageSource
	packageBinding    *PackageBinding
	TaskGroup         string
	credentialAliases map[string]string
	Execution         runtimeexec.Policy
	RequestID         string
	Metadata          map[string]any
	Ref               string
	Inputs            map[string]any
	Secrets           map[string]string
	Event             map[string]any
	SecretRefs        map[string]string
	RetryUncertain    bool
	actionContracts   map[string]ActionContract
	runID             string
	iteration         int
	ordered           bool
}

// Load snapshots and validates the entire reusable workflow closure before any
// subprocess starts. Definitions cannot change underneath an admitted run.
func (e *Executor) Load(ref string) (map[string]*Workflow, error) {
	remaining := int64(maxNamedSchemaExpansionBytes)
	all, err := loadWorkflowClosure(ref, func(ref string) (ResolvedRef, error) {
		return (Resolver{WorkspaceDir: e.sourceRoot(), DefinitionsDir: e.DefinitionsDir}).ResolveLocal(ref)
	}, func(resolved ResolvedRef) (*Workflow, error) {
		var data []byte
		if e.packageFiles != nil {
			entry, ok := e.packageFiles[resolved.Canonical]
			if !ok || entry.Mode.IsDir() {
				return nil, fmt.Errorf("workflow %s is absent from captured package", resolved.Canonical)
			}
			data = entry.Data
		} else {
			f, err := openAgentDefinitionFile(resolved.Path)
			if err != nil {
				return nil, err
			}
			info, statErr := f.Stat()
			if statErr != nil || !info.Mode().IsRegular() {
				_ = f.Close()
				if statErr != nil {
					return nil, statErr
				}
				return nil, fmt.Errorf("workflow %s must be a regular file", resolved.Canonical)
			}
			var readErr error
			data, readErr = readDefinition(f)
			_ = f.Close()
			if readErr != nil {
				return nil, readErr
			}
		}
		w, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", resolved.Canonical, err)
		}
		// Charge all private schema copies before validation or expansion can
		// normalize repeated references. The allowance spans the closure.
		if err := preflightNamedSchemaExpansion(w, &remaining); err != nil {
			return nil, fmt.Errorf("%s: %w", resolved.Canonical, err)
		}
		if err := Validate(w); err != nil {
			return nil, fmt.Errorf("%s: %w", resolved.Canonical, err)
		}
		if err := e.admitAgentDefinitions(w, resolved.Path); err != nil {
			return nil, err
		}
		// Expand local names before snapshotting, including handler contracts.
		for id, job := range w.Jobs {
			if err := expandLifecycleOutputs(w, job.Steps); err != nil {
				return nil, err
			}
			w.Jobs[id] = job
		}

		return w, nil
	}, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := e.validateLoadedAgents(all); err != nil {
		return nil, err
	}
	return all, nil
}

func (e *Executor) validateLoadedAgents(all map[string]*Workflow) error {
	if catalog, ok := e.Agents.(interface{ HasAgent(string) bool }); ok {
		for ref, w := range all {
			for _, j := range w.Jobs {
				for _, s := range lifecycleSteps(j.Steps) {
					for _, role := range s.Conversation {
						if !catalog.HasAgent(role) {
							return fmt.Errorf("%s references unconfigured conversation agent %q", ref, role)
						}
					}
					if strings.HasPrefix(s.Uses, "agent/") && !catalog.HasAgent(e.nativeRole()) {
						return fmt.Errorf("%s references unconfigured agent %q", ref, s.Uses)
					}
				}
			}
		}
	}
	return nil
}

func (e *Executor) Run(ctx context.Context, req RunRequest) (*Run, error) {
	// Each run gets its own credential redactor; the executor remains reusable.
	if e.Slots != nil && cap(e.Slots) == 0 {
		return nil, fmt.Errorf("execution capacity must be positive")
	}
	copy := *e
	e = &copy
	req.Secrets = maps.Clone(req.Secrets)
	e.runSecrets = req.Secrets
	if req.runID == "" {
		req.runID = randomID()
	}
	e.bundleOrigin = req.runID
	if err := e.prepareNativePlan(ctx, &req, req.runID); err != nil {
		return nil, err
	}
	if err := e.pinExecution(ctx); err != nil {
		return nil, err
	}
	req.Execution = e.CommandExecution
	e.redactionValues = e.redactions(req.Secrets)
	if j, ok := e.Store.(Journal); ok {
		e.Store = redactedStore{Journal: j, secrets: e.redactions(req.Secrets)}
	}

	if err := e.pinPackage(ctx, req.Package); err != nil {
		return nil, err
	}
	if e.packageBinding != nil && req.Ref != e.packageBinding.Workflow {
		return nil, fmt.Errorf("package workflow binding changed")
	}
	all, err := e.loadNativePlan(ctx, req.Ref)
	if err != nil {
		return nil, err
	}
	if err = e.admitSkills(ctx, all, &req); err != nil {
		return nil, err
	}
	if err = e.discoverExecution(ctx); err != nil {
		return nil, err
	}
	if err = e.preflight(ctx, all); err != nil {
		return nil, err
	}
	if e.Actions != nil && e.nativePlan == nil {
		req.Metadata, err = e.Actions.Admission(ctx, all)
		if err != nil {
			return nil, err
		}
	}
	if req.Metadata == nil {
		req.Metadata = map[string]any{}
	}
	req.Metadata["origin_run_id"] = req.runID
	if err := admitTaskGroup(&req); err != nil {
		return nil, err
	}
	req.actionContracts = e.actionContracts
	if err := e.stageExecutionNativePlan(ctx, &req); err != nil {
		return nil, err
	}
	ref, _ := CanonicalLocalRef(req.Ref)
	limit := e.MaxParallel
	if limit <= 0 {
		limit = 4
	}

	// Detach caller-owned input maps before workers read them.
	req.Inputs, _ = cloneJSONValue(req.Inputs).(map[string]any)
	req.Event, _ = cloneJSONValue(req.Event).(map[string]any)
	slots := e.Slots
	if slots == nil {
		slots = make(chan struct{}, limit)
	}
	e.Slots = slots
	run, runErr := e.execute(ctx, ref, req, all, slots, 0, nil)
	return safeResult(run, runErr, e.redactionValues)
}

func (e *Executor) execute(ctx context.Context, ref string, req RunRequest, all map[string]*Workflow, slots chan struct{}, depth int, existing *Run) (*Run, error) {
	req.packageBinding = e.packageBinding
	if depth > maxReusableWorkflowDepth {
		return nil, fmt.Errorf("reusable workflow depth exceeds %d", maxReusableWorkflowDepth)
	}
	if depth > 0 {
		origin := nativeString(req.Metadata, "origin_run_id")
		if err := e.checkEffectAdmission(ctx, origin); err != nil {
			return nil, err
		}
	}
	if depth == 0 {
		if req.NativePlan != nil {
			fingerprint, err := admittedBoundFingerprint(all, e.Roles, req.Execution, e.packageBinding)
			if err != nil {
				return nil, err
			}
			e.executionFingerprint = fingerprint
		} else {
			e.executionFingerprint = admittedFingerprint(all, e.Roles, req.Execution, e.packageBinding)
		}
	}
	ctx = context.WithValue(ctx, definitionKey{}, ref)
	if req.credentialAliases == nil {
		req.credentialAliases = map[string]string{}
		for key := range req.Secrets {
			if _, ok := e.runSecrets[key]; ok {
				req.credentialAliases[key] = key
			}
		}
	}
	w := all[ref]
	req.ordered = req.ordered || hasOrderedIteration(all)
	inputs, err := resolveInputs(w.On.WorkflowCall, req.Inputs, req.Secrets)
	if err != nil {
		return nil, err
	}
	if req.NativePlan != nil && nativePlanCredentialMaterial(inputs) {
		return nil, fmt.Errorf("input_identity_unverified")
	}
	if req.NativePlan != nil && req.nativeSkillText == nil {
		if e.nativePlanText == nil {
			e.nativePlanText = newNativeBoundSkillText(ctx)
		}
		req.nativeSkillText, err = e.nativePlanText.newContext(inputs)
		if err != nil {
			return nil, err
		}
	}
	run := existing
	if run == nil {
		id := req.runID
		if id == "" {
			id = randomID()
		}
		run = &Run{Version: 1, ID: id, WorkflowRef: ref, Status: RunStatusRunning, StartedAt: time.Now().UTC(), Jobs: map[string]JobExecution{}}
		if req.Metadata == nil {
			req.Metadata = map[string]any{}
		}
		if req.Metadata["origin_run_id"] == nil {
			req.Metadata["origin_run_id"] = run.ID
		}
		run.OriginID = nativeString(req.Metadata, "origin_run_id")
		if req.nativePlanBinding != nil {
			run.NativePlanSHA = req.nativePlanBinding.SHA256
		}
		if depth == 0 && (nativeString(req.Metadata, "task_group") != "" || hasDurableAgentTurns(all)) {
			// Foreground durable agent turns and task groups need the same
			// concrete owner that queued controller runs acquire through Claim.
			run.Owner = randomID()
		}
		if journal, ok := e.Store.(Journal); ok {
			snap, err := snapshotFor(all, req, e.Roles, e.MaxParallel)
			if err != nil {
				return run, err
			}
			if err = e.stageNativePlanOccurrence(ctx, *run, &snap); err != nil {
				return run, err
			}
			if err = e.verifyExecutionNativePlan(ctx, run, snap, req); err != nil {
				return run, err
			}
			if err = journal.Admit(ctx, run, snap); err != nil {
				return run, err
			}
		} else if err := e.save(ctx, run); err != nil {
			return run, err
		}
	} else {
		if req.NativePlan != nil {
			snap, err := snapshotFor(all, req, e.Roles, e.MaxParallel)
			if err != nil {
				return run, err
			}
			if e.stageNativePlanOccurrence(ctx, *run, &snap) != nil || e.verifyExecutionNativePlan(ctx, run, snap, req) != nil {
				return run, nativePlanInvalid()
			}
		}
		run.Status = RunStatusRunning
		run.Error = ""
		run.Outputs = nil
		run.FinishedAt = time.Time{}
		if err := e.save(ctx, run); err != nil {
			return run, err
		}
	}
	if depth == 0 {
		ctx = fenceContext(ctx, run)
	}
	req.runID = run.ID
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if depth == 0 {
		ctx = context.WithValue(ctx, containerCleanupCancelKey{}, cancel)
	}
	type completion struct {
		id     string
		result JobExecution
	}
	window, jobCtx := orchestrationChildren(ctx, len(w.Jobs))
	done := make(chan completion, window)
	started := map[string]bool{}
	for id := range run.Jobs {
		started[id] = true
	}
	active := 0
	order, _ := topoJobs(w.Jobs)
	var storeErr error
	for len(run.Jobs) < len(w.Jobs) {
		for _, id := range order {
			if active >= window || ctx.Err() != nil {
				break
			}
			if started[id] {
				continue
			}
			job := w.Jobs[id]
			ready := true
			needs := map[string]JobExecution{}
			for _, dep := range job.Needs {
				result, ok := run.Jobs[dep]
				if !ok || result.Status == RunStatusWaiting || result.Status == RunStatusInterrupted {
					ready = false
					break
				}
				needs[dep] = result
			}
			if !ready {
				continue
			}
			started[id] = true
			active++
			execute := func() {
				result := e.executeJob(jobCtx, id, job, inputs, req, needs, all, slots, depth)
				done <- completion{id, result}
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
		observeOrchestration(ctx, orchestrationObservation{phase: "wait", kind: "jobs", width: len(w.Jobs), active: active})
		finished := <-done
		active--
		run.Jobs[finished.id] = finished.result
		if storeErr == nil {
			if err := e.save(context.WithoutCancel(ctx), run); err != nil {
				storeErr = err
				cancel()
			}
		}
	}
	outcome := jobRunOutcome(w.Jobs, run.Jobs, order, req.ordered, ctx.Err(), storeErr)
	if w.On.WorkflowCall != nil && outcome.err == nil && outcome.status == RunStatusSucceeded {
		run.Outputs = map[string]any{}
		for key, output := range w.On.WorkflowCall.Outputs {
			value, err := renderString(output.Value, expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Jobs: run.Jobs})
			if err != nil {
				outcome = newRunOutcome(RunStatusFailed, err)
				break
			}
			run.Outputs[key] = value
		}
	}
	outcome.apply(run)
	if depth == 0 {
		if store := invocationStore(e.Store); store != nil {
			if err := store.BeginFinalization(context.WithoutCancel(ctx), run); err != nil {
				outcome = attentionRunOutcome(outcome, err)
				outcome.apply(run)
			}
		}
	}
	if depth == 0 && e.BeforeFinalize != nil {
		if err := e.BeforeFinalize(context.WithoutCancel(ctx), run.ID); err != nil {
			outcome = attentionRunOutcome(outcome, err)
		}
	}
	var final runFinalization
	if depth == 0 {
		if store := invocationStore(e.Store); store != nil {
			finalCtx := context.WithoutCancel(ctx)
			final.cleanupErr = errors.Join(store.ReconcileInvocations(finalCtx, run.ID), store.CheckInvocationCleanup(finalCtx, run.ID), store.CheckToolEffects(finalCtx, run.ID))
		}
	}
	final.cancelErr = ctx.Err()
	if depth == 0 {
		if store := invocationStore(e.Store); store != nil {
			if report, usageErr := store.Usage(context.WithoutCancel(ctx), run.ID); usageErr != nil {
				final.usageErr = usageErr
			} else {
				run.Usage = &report.Summary
			}
		}
	}
	if j := externalInputJournal(e.Store); j != nil && depth == 0 {
		final.control, final.controlErr = j.InputControl(context.WithoutCancel(ctx), run.ID)
	}
	outcome = finalizedRunOutcome(outcome, final, time.Now().UTC())
	outcome.apply(run)
	runErr := outcome.err
	if err := e.save(context.WithoutCancel(ctx), run); err != nil {
		return run, errors.Join(runErr, iterationPersistence(err, req.ordered))
	}
	if run.Status == RunStatusInterrupted && cancellationOnly(runErr) {
		runErr = nil
	}
	return run, runErr
}

func (e *Executor) executeJob(ctx context.Context, id string, job Job, inputs map[string]any, req RunRequest, needs map[string]JobExecution, all map[string]*Workflow, slots chan struct{}, depth int) JobExecution {
	if job.ForEach != nil {
		return e.executeIteration(ctx, id, job, inputs, req, needs, all, slots, depth)
	}
	limit := 1
	if job.Repeat != nil && job.Repeat.MaxAttemptsExpression == "" {
		limit = job.Repeat.MaxAttempts
	}
	var history []JobIteration
	previous := map[string]any{}
	for iteration := initialJobIteration; iteration <= limit; iteration++ {
		req.iteration = iteration
		result := e.executeJobOnce(ctx, id, job, inputs, req, needs, all, slots, depth, previous, &limit)
		history = append(history, JobIteration{Number: iteration, Status: result.Status, Outputs: result.Outputs, Steps: result.Steps, Error: result.Error})
		result.Iterations = history
		if job.Repeat == nil || result.Status != RunStatusSucceeded {
			return result
		}
		allowed, err := evalIf(job.Repeat.Until, expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Needs: needs, Steps: result.Steps, Iteration: map[string]any{"number": iteration, "previous": previous, "outputs": result.Outputs, "status": result.Status}})
		if err != nil {
			result.Status = executionFailureStatus(ctx, err)
			result.FailureClass = classifyFailure(err)
			result.UnsafeFailureClass = unsafeFailureClass(err)
			result.WorkerUnsafeFailureClass = unsafeWorkerFailureClass(err)
			result.FailureIdentities = failureIdentities(err)
			result.Error = err.Error()
			return result
		}
		if allowed {
			return result
		}
		previous = map[string]any{"outputs": result.Outputs, "status": result.Status, "steps": stepsAsMap(result.Steps)}
		if iteration == limit {
			result.Status = RunStatusFailed
			result.Error = fmt.Sprintf("repeat exhausted after %d attempts", limit)
			result.FailureClass = "limit"
			return result
		}
	}
	panic("invalid repeat limit")
}

func stepsAsMap(steps map[string]StepExecution) map[string]any {
	m := map[string]any{}
	for id, s := range steps {
		m[id] = map[string]any{"outputs": s.Outputs, "status": s.Status, "error": s.Error}
	}
	return m
}

func (e *Executor) executeJobOnce(ctx context.Context, id string, job Job, inputs map[string]any, req RunRequest, needs map[string]JobExecution, all map[string]*Workflow, slots chan struct{}, depth int, previous map[string]any, repeatLimit *int) (out JobExecution) {
	out = JobExecution{ID: id, Status: RunStatusSucceeded, Steps: map[string]StepExecution{}, Outputs: map[string]any{}}
	fail := func(err error) JobExecution {
		if onlyError(err, ErrExternalInputCanceled) {
			out.Status = RunStatusWaiting
			return out
		}
		out.Status = executionFailureStatus(ctx, err)
		out.Error = err.Error()
		out.FailureClass = classifyFailure(err)
		out.UnsafeFailureClass = unsafeFailureClass(err)
		out.WorkerUnsafeFailureClass = unsafeWorkerFailureClass(err)
		out.FailureIdentities = failureIdentities(err)
		return out
	}
	ec := expressionContext{skillText: req.nativeSkillText, Package: e.packageContext(), CredentialAliases: req.credentialAliases, Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Needs: needs, Steps: out.Steps, Metadata: req.Metadata, RunID: req.runID, JobID: id, Ordered: req.ordered, IterationNumber: req.iteration, Iteration: map[string]any{"number": req.iteration, "previous": previous}}
	if store := invocationStore(e.Store); store != nil {
		if err := checkNativeHandleJobAdmission(ctx, store.db, req.runID, id); err != nil {
			return fail(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := e.checkEffectAdmission(ctx, req.runID); err != nil {
		return fail(err)
	}
	for _, result := range needs {
		if result.Status == RunStatusNeedsAttention {
			out.Status = RunStatusSkipped
			return out
		}
	}
	if job.If == "" {
		for dep, result := range needs {
			// A continued failure counts as successful for dependency admission.
			w := allMustJob(all, req.Ref, dep)
			if result.Status != RunStatusSucceeded && !(result.Status == RunStatusFailed && w.ContinueOnError) {
				out.Status = RunStatusSkipped
				return out
			}
		}
	}
	allowed, err := evalIf(job.If, ec)
	if err != nil {
		return fail(err)
	}
	if !allowed {
		out.Status = RunStatusSkipped
		return out
	}
	if req.iteration == 1 && job.Repeat != nil && job.Repeat.MaxAttemptsExpression != "" {
		// Resolve only admitted jobs, before their first body dispatch. Skipped
		// or canceled jobs may have no dependency output or a disabled bound.
		limit, err := resolveInteger(job.Repeat.MaxAttemptsExpression, expressionContext{Package: e.packageContext(), Inputs: inputs, Secrets: req.Secrets, Event: req.Event, Needs: needs}, 1, 100)
		if err == nil {
			journal := iterationJournal(e.Store)
			if journal == nil {
				err = fmt.Errorf("expression repeat limits require a durable IterationJournal")
			} else {
				checkpoint, lookupErr := journal.IterationRun(ctx, req.runID, nativeString(req.Metadata, "iteration_logical_run_id"), "$repeat/"+id)
				err = lookupErr
				if err == nil {
					err = journal.PinIteration(ctx, repeatBoundPlan(checkpoint, "$repeat/"+id, job.Repeat, limit))
				}
			}
		}
		if err != nil {
			out.Status = RunStatusNeedsAttention
			out.Error = err.Error()
			out.FailureClass = classifyFailure(err)
			out.UnsafeFailureClass = unsafeFailureClass(err)
			out.WorkerUnsafeFailureClass = unsafeWorkerFailureClass(err)
			out.FailureIdentities = failureIdentities(err)
			return out
		}
		*repeatLimit = limit
	}
	if job.Uses != "" {
		args, err := renderMap(job.With, ec)
		if err != nil {
			return fail(err)
		}
		childReq := RunRequest{callerDeadline: req.callerDeadline, NativePlan: req.NativePlan, nativePlanBinding: nativePlanChildBinding(req.nativePlanBinding), credentialAliases: forwardCredentialAliases(job.Secrets, req.credentialAliases), ordered: req.ordered, Execution: req.Execution, Ref: job.Uses, Inputs: args, Event: req.Event, Secrets: map[string]string{}, Metadata: req.Metadata}
		switch secretMap := job.Secrets.(type) {
		case string:
			if secretMap != "inherit" {
				return fail(fmt.Errorf("secrets must be inherit or a mapping"))
			}
			childReq.Secrets = req.Secrets
		case map[string]any:
			for key, v := range secretMap {
				val, err := renderValue(v, ec)
				if err != nil {
					return fail(err)
				}
				s, ok := val.(string)
				if !ok {
					return fail(fmt.Errorf("secret %s must be a string", key))
				}
				childReq.Secrets[key] = s
			}
		case nil:
		default:
			return fail(fmt.Errorf("secrets must be inherit or a mapping"))
		}
		ref, _ := CanonicalLocalRef(job.Uses)
		childReq.actionContracts = req.actionContracts
		childReq.SecretRefs = req.SecretRefs
		childReq.RetryUncertain = req.RetryUncertain
		childReq.runID = reusableChildID(req.runID, id, req.iteration)
		childReq.reusable = &reusableInvocation{ParentRunID: req.runID, JobID: id, Iteration: req.iteration}
		if logical := nativeString(req.Metadata, "iteration_logical_run_id"); req.ordered {
			if logical == "" {
				logical = req.runID
			}
			childReq.Metadata, _ = cloneJSONValue(req.Metadata).(map[string]any)
			childReq.Metadata["iteration_logical_run_id"] = actionHash([]any{logical, id, req.iteration})
		}
		var existing *Run
		if journal, ok := e.Store.(Journal); ok {
			saved, savedSnap, loadErr := loadReusableChild(ctx, journal, req.runID, id, req.iteration)
			if loadErr == nil {
				if saved.WorkflowRef != ref || !(len(args) == 0 && len(savedSnap.Inputs) == 0 || JSONValuesEqual(args, savedSnap.Inputs)) {
					return fail(fmt.Errorf("%w: reusable workflow inputs or definition changed for %s", ErrActionIntegrity, id))
				}
				childReq.runID = saved.ID
				if saved.Status == RunStatusSucceeded && !iterationRetry(saved) {
					out.ChildRunID = saved.ID
					out.ChildJobs = saved.Jobs
					out.Outputs = saved.Outputs
					return out
				}
				childReq.nativePlanBinding = savedSnap.NativePlan
				existing = saved
				resetIterationDependents(existing, all)
			} else if !errors.Is(loadErr, sql.ErrNoRows) {
				return fail(loadErr)
			}
		}
		child, err := e.execute(ctx, ref, childReq, all, slots, depth+1, existing)
		if err != nil {
			result := fail(err)
			if child != nil {
				result.ChildRunID, result.ChildJobs = child.ID, child.Jobs
				result.Outputs = child.Outputs
				if child.Status == RunStatusNeedsAttention {
					result.Status = RunStatusNeedsAttention
				}
			}
			suspended, proofErr := e.inputSuspension(context.WithoutCancel(ctx), child, err, req)
			if proofErr != nil {
				combined := errors.Join(err, proofErr)
				result.Error, result.FailureClass, result.UnsafeFailureClass, result.WorkerUnsafeFailureClass, result.FailureIdentities = combined.Error(), classifyFailure(combined), unsafeFailureClass(combined), unsafeWorkerFailureClass(combined), failureIdentities(combined)
				if result.Status != RunStatusNeedsAttention {
					result.Status = executionFailureStatus(ctx, combined)
				}
				return result
			}
			if suspended {
				result.Status, result.Error, result.FailureClass, result.UnsafeFailureClass, result.WorkerUnsafeFailureClass, result.FailureIdentities = RunStatusInterrupted, "", "", "", "", nil
			}
			return result
		}
		out.Status = child.Status
		out.ChildRunID = child.ID
		out.ChildJobs = child.Jobs
		out.Outputs = child.Outputs
		return out
	}
	if job.Container != nil && e.Boundary != nil {
		ctx = context.WithValue(ctx, jobContainerKey{}, &jobContainerScope{})
	}
	if job.Container != nil && e.Boundary == nil {
		if store := invocationStore(e.Store); store != nil {
			attempts, err := store.Attempts(ctx, ec.RunID)
			if err != nil {
				return fail(err)
			}
			for _, a := range attempts {
				completed := a.Status == RunStatusSucceeded || !a.FinishedAt.IsZero() || a.Phase == "lifecycle_task_completed"
				if a.RunID == ec.RunID && a.JobID == id && a.Iteration == req.iteration && completed && !e.isStructuredAttempt(ctx, a) {
					return fail(fmt.Errorf("%w: shared job %s lost transient container state after completed commands; start a new run", ErrActionIntegrity, id))
				}
			}
		}
		source, err := e.newJobCapturedSource(ctx, req, id, job)
		if err != nil {
			return fail(err)
		}
		scope := &jobContainerScope{implementation: job.Container.Implementation, slots: slots, executor: e, source: source}
		ctx = context.WithValue(ctx, jobContainerKey{}, scope)
		defer func() {
			if err := scope.close(ctx); err != nil {
				out = fail(errors.Join(err, lifecycleError(StepExecution{Status: out.Status, Error: out.Error, FailureClass: out.FailureClass, UnsafeFailureClass: retainedJobUnsafeClass(out), WorkerUnsafeFailureClass: retainedJobWorkerUnsafeClass(out), FailureIdentities: retainedJobFailureIdentities(out)})))
			}
		}()
	}
	status, err := e.executeStepSequence(ctx, job.Steps, "", ec, req, slots)
	if err != nil {
		return fail(err)
	}
	if status == RunStatusWaiting {
		out.Status = RunStatusWaiting
		return out
	}
	for key, expr := range job.Outputs {
		value, err := renderString(expr, ec)
		if err != nil {
			return fail(err)
		}
		out.Outputs[key] = value
	}
	return out
}

func allMustJob(all map[string]*Workflow, ref, id string) Job {
	canonical, _ := CanonicalLocalRef(ref)
	if w := all[canonical]; w != nil {
		return w.Jobs[id]
	}
	return Job{}
}

func (e *Executor) executeStep(ctx context.Context, step Step, ec expressionContext, slots chan struct{}) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Declared steps and lifecycle children verify their own imminent boundary
	// before entering this leaf dispatcher. Repeating the whole family read here
	// would reconstruct the same capture twice within one step.
	if e.nativePlan != nil {
		ec.nativePlanInputs = newNativePlanInputMaterialization(ctx)
	}
	if err := e.checkEffectAdmission(ctx, ec.RunID); err != nil {
		return nil, err
	}
	if e.Ready != nil {
		if err := e.Ready(ctx); err != nil {
			if cancellationOnly(err) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %v", operational.ErrUnavailable, err)
		}
	}
	form := describeStep(step)
	if ec.Ordered && form.Operation != stepAgent {
		if err := e.iterationEvidence(ctx, RunRequest{runID: ec.RunID, Metadata: ec.Metadata}); err != nil {
			return nil, err
		}
	}
	if form.Operation == stepControllerAction {
		if e.Actions == nil {
			return nil, fmt.Errorf("controller actions are not configured")
		}
		args, err := renderMap(step.With, ec)
		if err != nil {
			return nil, err
		}
		return e.Actions.RunAction(ctx, ActionRequest{RunID: ec.RunID, JobID: ec.JobID, StepID: step.ID, Iteration: ec.IterationNumber, Uses: step.Uses, With: args, Metadata: ec.Metadata, Secrets: e.redactions(ec.Secrets), Needs: ec.Needs, Steps: ec.Steps})
	}
	if form.Operation == stepCommand || form.Operation == stepContainer {
		return e.executeCommand(ctx, step, ec, slots)
	}
	// Native calls check the complete prefix at the imminent call boundary below.
	// Preparation failures still retain the original integrity-first refusal.
	prepareFailure := func(failure error) (map[string]any, error) {
		if ec.Ordered && form.Operation == stepAgent {
			if err := e.iterationEvidence(ctx, RunRequest{runID: ec.RunID, Metadata: ec.Metadata}); err != nil {
				return nil, err
			}
		}
		return nil, failure
	}
	if e.Agents == nil {
		return prepareFailure(fmt.Errorf("agent runner is required"))
	}
	args, err := renderMap(step.With, ec)
	if err != nil {
		return prepareFailure(err)
	}
	prompt, err := agentTaskMessage(args)
	if err != nil {
		return prepareFailure(err)
	}
	workspace := nativeString(args, "workspace")
	if workspace != "" && !filepath.IsAbs(workspace) {
		workspace = filepath.Join(e.WorkspaceDir, workspace)
	}
	contract, err := parseRuntimeAgentOutputContract(args["output"])
	if err != nil {
		return prepareFailure(err)
	}
	if contract != nil {
		if err := contract.Validate(); err != nil {
			return prepareFailure(structuredOutputFailure(err.Error()))
		}
		originalSchema, _ := json.Marshal(contract.Schema)
		safeSchema, _ := json.Marshal(redactValue(contract.Schema, e.redactions(ec.Secrets)))
		if string(originalSchema) != string(safeSchema) {
			return prepareFailure(fmt.Errorf("structured schema contains credential material; use a credential reference outside the schema"))
		}
		prompt = agentTaskOutputPrompt(prompt, contract)
	}
	invocation := ""
	if ec.Attempt != nil {
		invocation = ec.Attempt.ID
	}
	owner := nativeString(ec.Metadata, "origin_run_id")
	if owner == "" {
		owner = ec.RunID
	}
	turns, err := agentTaskTurns(args["turns"])
	if expression, ok := step.With["turns"].(string); ok && wholeExpression(expression) {
		turns, err = resolveInteger(expression, ec, 1, 1<<31-1)
	}
	if err != nil {
		return prepareFailure(err)
	}
	req := AgentRequest{RunID: owner, InvocationID: invocation, AgentID: e.nativeRole(), Definition: step.Definition, Skill: step.Skill, Input: args["input"], Turns: turns, Model: nativeString(args, "model"), Prompt: prompt, Workspace: workspace, Output: contract}
	if step.Uses != "agent/run" {
		return prepareFailure(fmt.Errorf("only agent/run accepts native definitions"))
	}
	a := ec.Attempt
	if a == nil {
		a = &Attempt{}
	}
	persist := func() error {
		if journal, ok := e.Store.(Journal); ok && ec.Attempt != nil {
			return journal.RecordAttempt(context.WithoutCancel(ctx), *a)
		}
		return nil
	}
	call := func(request AgentRequest) (map[string]any, error) {
		if ec.Ordered {
			if err := e.iterationEvidence(ctx, RunRequest{runID: ec.RunID, Metadata: ec.Metadata}); err != nil {
				return nil, err
			}
		}
		return e.executeAgentTask(ctx, step, ec, request)
	}

	var outputs map[string]any
	if contract != nil && schemaPhase(a.Phase) {
		// Retained task/repair output can return without a native call. It still
		// needs one fresh prefix check before reuse or schema repair admission.
		if ec.Ordered {
			if err := e.iterationEvidence(ctx, RunRequest{runID: ec.RunID, Metadata: ec.Metadata}); err != nil {
				return nil, err
			}
		}
		outputs = cloneJSONValue(a.TaskOutputs).(map[string]any)
		if len(a.RepairOutputs) > 0 {
			outputs = cloneJSONValue(a.RepairOutputs[len(a.RepairOutputs)-1]).(map[string]any)
		}
		if outputs == nil {
			outputs = map[string]any{}
		}
	} else {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		outputs, err = call(req)
		if err != nil {
			return outputs, err
		}
		if outputs == nil {
			return nil, fmt.Errorf("agent returned no outputs")
		}
		if contract == nil {
			return outputs, nil
		}
		a.TaskOutputs = cloneJSONValue(outputs).(map[string]any)
		a.TaskAttemptID = a.ID
		a.Phase = "task_completed"
		if err = persist(); err != nil {
			return outputs, err
		}
	}
	repairs := contract.RepairAttempts
	if repairs > 3 {
		repairs = 3
	}
	repairLimit := a.RepairCount + repairs
	for {
		if err := ctx.Err(); err != nil {
			return outputs, err
		}
		responseText := nativeString(outputs, "text")
		if structured, ok := outputs["structured"]; ok {
			encoded, err := json.Marshal(structured)
			if err != nil {
				return failedSchemaOutputs(outputs), err
			}
			responseText = string(encoded)
		}
		validated := ValidateAgentStructuredOutput(responseText, contract)
		if validated.Valid {
			outputs["structured"] = validated.Structured
			outputs["schema_repair_count"] = a.RepairCount
			return outputs, nil
		}
		if a.RepairCount >= repairLimit {
			return failedSchemaOutputs(outputs), structuredOutputFailure(fmt.Sprintf("invalid structured output: %s (schema repair exhausted)", validated.Error))
		}
		req.RepairOnly = true
		req.Prompt = "Previous response failed validation: " + validated.Error + "\nFormat the following data as a corrected complete JSON value. Do not execute tools or repeat the original task.\n" + responseText + "\n" + contract.Instruction()
		previousPhase := a.Phase
		a.RepairCount++
		a.Phase = "repair_admitted"
		if err := persist(); err != nil {
			a.RepairCount--
			a.Phase = previousPhase
			return failedSchemaOutputs(outputs), err
		}
		repaired, err := call(req)
		if err != nil {
			return failedSchemaOutputs(outputs), fmt.Errorf("structured output repair failed: %w", err)
		}
		if repaired == nil {
			return failedSchemaOutputs(outputs), structuredOutputFailure("structured output repair returned no result")
		}
		a.RepairOutputs = append(a.RepairOutputs, cloneJSONValue(repaired).(map[string]any))
		a.Phase = "repair_completed"
		if err = persist(); err != nil {
			return failedSchemaOutputs(outputs), err
		}
		outputs = repaired
	}

}

func (e *Executor) save(ctx context.Context, run *Run) error {
	if e.Store != nil {
		if _, ok := e.Store.(Journal); !ok {
			return e.Store.Save(ctx, redactRun(run, e.redactionValues))
		}
		return e.Store.Save(ctx, run)
	}
	return nil
}

func randomID() string {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(token[:])
}

// Resume uses the admitted closure, never current workflow files. Uncertain
// attempts require an explicit acknowledgement before another effect is launched.
func (e *Executor) Resume(ctx context.Context, id string, secrets map[string]string, retry bool) (result *Run, err error) {
	if e.Slots != nil && cap(e.Slots) == 0 {
		return nil, fmt.Errorf("execution capacity must be positive")
	}
	copy := *e
	e = &copy
	journal, ok := e.Store.(Journal)
	if !ok {
		return nil, fmt.Errorf("legacy JSON records cannot resume")
	}
	run, snap, bound, err := e.loadVerifiedNativePlan(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx, deadlineCancel, err := WithOriginalCallerDeadline(ctx, snap.CallerDeadline)
	if err != nil {
		return nil, err
	}
	defer deadlineCancel()
	secrets = maps.Clone(secrets)
	e.runSecrets = secrets
	e.redactionValues = e.redactions(secrets)
	defer func() { result, err = safeResult(result, err, e.redactionValues) }()
	e.Store = redactedStore{Journal: journal, secrets: e.redactionValues}
	if snap.NativePlan != nil {
		if bound == nil {
			return nil, nativePlanInvalid()
		}
		if err := e.realizeNativePlanCapacity(bound.Capture); err != nil {
			return nil, err
		}
		e.MaxParallel = snap.Parallel
		if len(secrets) != 0 && len(snap.SecretRefs) == 0 {
			return nil, nativePlanInvalid()
		}
		if env := bound.Capture.selection.Envelope; env != nil {
			for name := range secrets {
				if _, ok := env.SecretRefs[name]; !ok {
					return nil, nativePlanInvalid()
				}
			}
		}
		e.nativePlan = bound
	}
	// Check the retained closure before admission or an unanswered-wait return.
	// A legacy Journal can load input runs without exposing the input extension.
	if hasInputWait(snap.Definitions) && externalInputJournal(e.Store) == nil {
		return nil, fmt.Errorf("input/wait requires a durable ExternalInputJournal (%s)", DurableExternalInputV1)
	}
	e.bundleOrigin = run.ID
	if store := invocationStore(e.Store); store != nil {
		if err = store.verifyRunHelperAssets(ctx, run.ID, snap); err != nil {
			return nil, err
		}
		// Check journal integrity before admission or an unanswered-wait return.
		if _, err = store.skillOccurrences(ctx, run.ID); err != nil {
			return nil, err
		}
		if err = store.verifySkillContinuations(ctx, run.ID); err != nil {
			return nil, err
		}
	}
	if err := e.restorePackage(ctx, run.ID, snap); err != nil {
		return nil, err
	}
	e.CommandExecution = snap.Execution
	if snap.NativePlan != nil {
		fingerprint, err := admittedBoundFingerprint(snap.Definitions, snap.Roles, snap.Execution, snap.Package)
		if err != nil {
			return nil, err
		}
		e.executionFingerprint = fingerprint
	} else {
		e.executionFingerprint = admittedFingerprint(snap.Definitions, snap.Roles, snap.Execution, snap.Package)
	}
	if origin := nativeString(snap.Metadata, "origin_run_id"); origin != "" && origin != run.ID {
		return nil, fmt.Errorf("resume originating run %s", origin)
	}
	if run.Status == RunStatusRunning {
		return nil, fmt.Errorf("run is still owned; recover it before resume")
	}
	if run.Status != RunStatusQueued {
		if admissions, ok := journal.(interface {
			QueueResume(context.Context, string, string, bool, int) (*Run, error)
		}); ok {
			run, err = admissions.QueueResume(ctx, id, "", retry, 0)
			if err != nil {
				return nil, err
			}
		}
	}
	if run.Status == RunStatusWaiting || run.Status == RunStatusInterrupted {
		return run, nil
	}
	if e.ActionFactory != nil && e.nativePlan == nil {
		actions, err := e.ActionFactory(snap.Roles)
		if err != nil {
			return nil, err
		}
		e.Actions = actions
	}
	roleRunner := e.RoleRunner
	if roleRunner == nil {
		if source, ok := e.Agents.(interface {
			RunnerForRoles(json.RawMessage) (AgentRunner, error)
		}); ok {
			roleRunner = source.RunnerForRoles
		}
	}
	if roleRunner != nil {
		runner, err := roleRunner(snap.Roles)
		if err != nil {
			return nil, err
		}
		e.Agents = runner
		e.redactionValues = e.redactions(secrets)
		e.Store = redactedStore{Journal: journal, secrets: e.redactionValues}
	}
	if e.nativePlan != nil {
		engine, ok := e.Agents.(NativePlanEngine)
		if !ok || e.checkCapturedNativePlanEnvelope(e.nativePlan.Capture) != nil || engine.VerifyNativePlan(ctx, e.nativePlan.Capture, e.nativePlan.Engine, *run, snap) != nil {
			return nil, nativePlanInvalid()
		}
	}
	for _, key := range snap.RequiredSecrets {
		if _, ok := secrets[key]; !ok {
			return nil, fmt.Errorf("secret %q must be available again", key)
		}
	}
	if snap.NativePlan != nil {
		hashes, hashErr := nativeSnapshotHashes(snap.Definitions)
		if snap.Package != nil && snap.Package.Dispatch != nil {
			hashes[DispatchSnapshotHashKey] = actionHash(snap.Package)
		}
		if hashErr != nil || !reflect.DeepEqual(hashes, snap.Hashes) {
			return nil, nativePlanInvalid()
		}
	} else {
		for ref, w := range snap.Definitions {
			b, err := json.Marshal(w)
			if err != nil {
				return nil, err
			}
			hash := sha256.Sum256(b)
			if hex.EncodeToString(hash[:]) != snap.Hashes[ref] {
				return nil, fmt.Errorf("snapshot hash mismatch for %s", ref)
			}
		}
	}
	if err = e.validateSkillOccurrences(ctx, run.ID); err != nil {
		return nil, err
	}
	if err = e.validateRetainedSkills(ctx, snap.Definitions); err != nil {
		return nil, err
	}
	if err = e.preflight(ctx, snap.Definitions); err != nil {
		return nil, err
	}
	if e.Slots == nil {
		limit := snap.Parallel
		if limit <= 0 {
			limit = 4
		}
		e.Slots = make(chan struct{}, limit)
	}
	e.Roles = snap.Roles
	if err = e.validateIterationRecovery(ctx, run, snap, secrets); err != nil {
		return nil, err
	}
	if run.Status == RunStatusSucceeded && !iterationRetry(run) {
		if err = e.validateCompletedContainerActions(ctx, run, snap); err != nil {
			return nil, err
		}
		return run, nil
	}
	previousStatus := run.Status
	run.Status = RunStatusRunning
	if err = journal.Claim(ctx, run, previousStatus); err != nil {
		return nil, err
	}
	if err = errors.Join(e.validateActionRecovery(fenceContext(ctx, run), run.ID, snap), e.validateInputRecovery(fenceContext(ctx, run), run.ID)); err != nil {
		run.Status = RunStatusNeedsAttention
		run.Error = err.Error()
		run.FinishedAt = time.Now().UTC()
		return run, errors.Join(err, e.save(fenceContext(ctx, run), run))
	}
	resetIterationDependents(run, snap.Definitions)
	req := RunRequest{callerDeadline: snap.CallerDeadline, RequestID: snap.RequestID, NativePlan: e.nativePlan, nativePlanBinding: snap.NativePlan, skillInputs: snap.SkillInputs, reusable: snap.ReusableInvocation, credentialAliases: snap.CredentialAliases, actionContracts: snap.ActionContracts, Execution: snap.Execution, Ref: run.WorkflowRef, Inputs: snap.Inputs, Event: snap.Event, Secrets: secrets, SecretRefs: snap.SecretRefs, RetryUncertain: retry, Metadata: snap.Metadata}
	slots := e.Slots
	if slots == nil {
		limit := snap.Parallel
		if limit <= 0 {
			limit = 4
		}
		slots = make(chan struct{}, limit)
	}
	result, runErr := e.execute(ctx, run.WorkflowRef, req, snap.Definitions, slots, 0, run)
	return result, runErr
}

func (e *Executor) redactions(secrets map[string]string) map[string]string {
	if source, ok := e.Agents.(interface{ SecretValues() map[string]string }); ok {
		return MergeRedactionValues(secrets, source.SecretValues())
	}
	return MergeRedactionValues(secrets)
}

func failedSchemaOutputs(outputs map[string]any) map[string]any {
	out, _ := cloneJSONValue(outputs).(map[string]any)
	if structured, ok := out["structured"]; ok {
		out["native_structured"] = structured
		delete(out, "structured")
	}
	return out
}
