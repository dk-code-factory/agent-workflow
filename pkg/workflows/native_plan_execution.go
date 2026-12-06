package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// NativePlanExecution carries captured comparison inputs, never a successful
// report or a user-provided verifier. Only the actual configured engine can
// derive controls and compare them before fresh or retained execution.
type NativePlanExecution struct {
	ExpectedIdentity string
	Entry            string
	Capture          *NativePlanCapture
	Engine           json.RawMessage
}

type NativePlanEngine interface {
	NativePlanVerifier
	NativePlanControls(context.Context, *NativePlanCapture, json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error)
}

// NativePlanAdmissionVerifier compares a fresh source-only envelope before
// setup. It must verify actual engine identity/configuration and every supplied
// control without requiring retained witnesses or runtime-produced contracts.
// Retained verification remains separate and always requires its owned witness.
type NativePlanAdmissionVerifier interface {
	VerifyNativePlanAdmission(context.Context, *NativePlanCapture, json.RawMessage, Run, Snapshot) error
}

type executorPlanVerifier struct {
	executor *Executor
	engine   NativePlanEngine
}

func (v executorPlanVerifier) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if v.executor.checkCapturedNativePlanEnvelope(capture) != nil {
		return nativePlanInvalid()
	}
	return v.engine.VerifyNativePlan(ctx, capture, raw, run, snap)
}

func (v executorPlanVerifier) VerifyNativePlanAdmission(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if v.executor.checkCapturedNativePlanEnvelope(capture) != nil {
		return nativePlanInvalid()
	}
	admission, ok := v.engine.(NativePlanAdmissionVerifier)
	if !ok {
		return nativePlanInvalid()
	}
	return admission.VerifyNativePlanAdmission(ctx, capture, raw, run, snap)
}

func (v executorPlanVerifier) PrepareNativePlanVerification(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, origin string) (NativePlanVerifier, error) {
	if v.executor.checkCapturedNativePlanEnvelope(c) != nil {
		return nil, nativePlanInvalid()
	}
	factory, ok := v.engine.(NativePlanVerifierFactory)
	if !ok {
		return v, nil
	}
	prepared, err := factory.PrepareNativePlanVerification(ctx, c, raw, origin)
	if err != nil {
		return nil, err
	}
	legacy := NativePlanVerifierFunc(func(ctx context.Context, capture *NativePlanCapture, engine json.RawMessage, r Run, s Snapshot) error {
		if v.executor.checkCapturedNativePlanEnvelope(capture) != nil {
			return nativePlanInvalid()
		}
		return prepared.VerifyNativePlan(ctx, capture, engine, r, s)
	})
	return &preparedRetainedNativePlanVerifier{NativePlanVerifier: legacy, verify: func(ctx context.Context, capture *NativePlanCapture, engine json.RawMessage, member *nativePlanRetainedCheckpoint) error {
		if v.executor.checkCapturedNativePlanEnvelope(capture) != nil {
			return nativePlanInvalid()
		}
		return verifyNativePlanRetained(ctx, prepared, capture, engine, member.run, member.snapshot, member)
	}}, nil
}

func (e *Executor) standardNativePlanEnvelope(c *NativePlanCapture) error {
	expected, err := c.ExecutionCapacity()
	if err != nil {
		return err
	}
	parallel := e.MaxParallel
	if parallel == 0 {
		parallel = expected
	}
	if parallel != expected || e.Slots != nil && cap(e.Slots) != expected || e.Workers == nil || !reflect.DeepEqual(WorkerLimitsWithDefaults(e.Workers.Limits), DefaultWorkerLimits()) {
		return fmt.Errorf("unsupported_native_plan_execution_envelope")
	}
	e.Workers.mu.Lock()
	defer e.Workers.mu.Unlock()
	_, _, err = e.nativePlanCapacity(expected)
	return err
}

// nativePlanCapacity compares configured boundaries without initializing runtime
// work. The worker lock must be held; nil fields retain standard default setup.
func (e *Executor) nativePlanCapacity(expected int) (chan struct{}, *Capacity, error) {
	var slots chan struct{}
	var pool *Capacity
	for _, candidate := range []chan struct{}{e.Slots, e.Workers.Slots} {
		if candidate != nil {
			if cap(candidate) != expected || slots != nil && candidate != slots {
				return nil, nil, fmt.Errorf("unsupported_native_plan_execution_envelope")
			}
			slots = candidate
		}
	}
	for _, candidate := range []*Capacity{e.Capacity, e.Workers.Capacity} {
		if candidate != nil {
			if candidate.Slots == nil || cap(candidate.Slots) != expected || slots != nil && candidate.Slots != slots || pool != nil && candidate != pool {
				return nil, nil, fmt.Errorf("unsupported_native_plan_execution_envelope")
			}
			slots, pool = candidate.Slots, candidate
		}
	}
	return slots, pool, nil
}

// realizeNativePlanCapacity gives the captured scheduler profile the same
// boundary across commands, workers and suspended broker callbacks.
func (e *Executor) realizeNativePlanCapacity(c *NativePlanCapture) error {
	expected, err := c.ExecutionCapacity()
	if err != nil {
		return err
	}
	e.Workers.mu.Lock()
	defer e.Workers.mu.Unlock()
	slots, pool, err := e.nativePlanCapacity(expected)
	if err != nil {
		return err
	}
	if slots == nil {
		slots = make(chan struct{}, expected)
	}
	if pool == nil {
		pool = &Capacity{Slots: slots}
	}
	e.Slots, e.Capacity = slots, pool
	e.Workers.Slots, e.Workers.Capacity = slots, pool
	return nil
}

// nativePlanHistoryEngine is a trusted actual-engine read capability. It does
// not satisfy a current execution/admission comparison.
type nativePlanHistoryEngine interface {
	PrepareNativePlanHistory(context.Context, *NativePlanCapture, json.RawMessage, string) (NativePlanVerifier, error)
}

type retainedReadPolicy struct {
	current executorPlanVerifier
	store   *SQLiteStore
}

func (v retainedReadPolicy) currentVerifier() NativePlanVerifier { return v.current }
func (v retainedReadPolicy) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, snap Snapshot) error {
	prepared, err := v.PrepareNativePlanVerification(ctx, c, raw, r.OriginID)
	if err != nil {
		return err
	}
	return prepared.VerifyNativePlan(ctx, c, raw, r, snap)
}
func (v retainedReadPolicy) PrepareNativePlanVerification(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, origin string) (NativePlanVerifier, error) {
	// Compatible current families need no history scan or source recapture.
	preparedCurrent, currentErr := v.current.PrepareNativePlanVerification(ctx, c, raw, origin)
	if currentErr == nil && preparedCurrent != nil {
		return preparedCurrent, nil
	}
	if currentErr == nil {
		currentErr = nativePlanInvalid()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	history, ok := v.current.engine.(nativePlanHistoryEngine)
	if !ok {
		return nil, currentErr
	}
	stamp, eligible, err := v.store.completedNativeHistory(ctx, origin)
	if err != nil {
		return nil, err
	}
	if !eligible {
		return nil, currentErr
	}
	if v.current.executor.checkCapturedNativePlanEnvelope(c) != nil {
		return nil, nativePlanInvalid()
	}
	prepared, err := history.PrepareNativePlanHistory(ctx, c, raw, origin)
	if err != nil {
		return nil, err
	}
	return NativePlanVerifierFunc(func(ctx context.Context, actual *NativePlanCapture, engine json.RawMessage, r Run, snap Snapshot) error {
		if actual != c || v.current.executor.checkCapturedNativePlanEnvelope(c) != nil {
			return nativePlanInvalid()
		}
		if err := prepared.VerifyNativePlan(ctx, actual, engine, r, snap); err != nil {
			return err
		}
		after, valid, err := v.store.completedNativeHistory(ctx, origin)
		if err != nil {
			return err
		}
		if !valid || after != stamp {
			return nativePlanInvalid()
		}
		return nil
	}), nil
}

// ConfigureNativePlanVerification installs only the actual configured engine,
// before a controller begins recovery or any concurrent storage readers start.
// Legacy engines do not activate bound records.
func (e *Executor) ConfigureNativePlanVerification() error {
	store := invocationStore(e.Store)
	engine, ok := e.Agents.(NativePlanEngine)
	if store == nil || !ok {
		return nil
	}
	store.configureNativePlanVerifier(retainedReadPolicy{current: executorPlanVerifier{executor: e, engine: engine}, store: store})
	return nil
}

// VerifyNativePlan is SELECT/owned-read only. Controllers call it before queue
// admission, secret resolution, factories and recovery mutations; Load repeats
// retained-family verification at the actual storage/execution boundary.
func (e *Executor) VerifyNativePlan(ctx context.Context, id string) error {
	_, _, _, err := e.loadVerifiedNativePlan(ctx, id)
	return err
}

func (e *Executor) prepareNativePlan(ctx context.Context, req *RunRequest, origin string) error {
	if req.NativePlan == nil {
		return nil
	}
	if err := e.standardNativePlanEnvelope(req.NativePlan.Capture); err != nil {
		return err
	}
	provided := req.NativePlan
	if provided.Capture == nil || len(provided.ExpectedIdentity) != 64 || !hexID(provided.ExpectedIdentity) || provided.Entry != req.Ref || e.WorkspaceDir != provided.Capture.selection.Workspace || !JSONValuesEqual(req.Inputs, provided.Capture.selection.Inputs) || req.Package != nil && provided.Capture.selection.Envelope == nil || e.packageBinding != nil || e.packageFiles != nil || e.DefinitionsDir != "" || len(req.Event) != 0 || len(req.Metadata) != 0 || req.RequestID != "" && provided.Capture.selection.Envelope == nil || req.TaskGroup != "" || req.RetryUncertain || (len(req.Secrets) != 0 || len(req.SecretRefs) != 0) && provided.Capture.selection.Envelope == nil || req.SkillSources != nil || req.credentialAliases != nil || len(req.actionContracts) != 0 || (e.Actions != nil || e.ActionFactory != nil) && provided.Capture.selection.Envelope == nil {
		return nativePlanInvalid()
	}
	engine, ok := e.Agents.(NativePlanEngine)
	if !ok {
		return nativePlanInvalid()
	}
	if env := provided.Capture.selection.Envelope; env != nil {
		if req.RequestID != env.RequestID || !JSONValuesEqual(req.SecretRefs, env.SecretRefs) {
			return nativePlanInvalid()
		}
		req.credentialAliases = map[string]string{}
		for name := range req.Secrets {
			if _, ok := env.SecretRefs[name]; !ok {
				return nativePlanInvalid()
			}
			req.credentialAliases[name] = name
		}
		if e.Boundary != nil {
			identity, ok := e.Boundary.(interface{ NativePlanBoundaryIdentity() string })
			if !ok || env.BoundaryIdentity == "" || identity.NativePlanBoundaryIdentity() != env.BoundaryIdentity {
				return nativePlanInvalid()
			}
		} else if env.BoundaryIdentity != "" {
			return nativePlanInvalid()
		}
		p, err := provided.Capture.packageSource(ctx)
		if err != nil {
			return err
		}
		if req.Package != nil && (p == nil || !SamePackage(&req.Package.Binding, &p.Binding) || !JSONValuesEqual(req.Package.Entries, p.Entries)) {
			return nativePlanInvalid()
		}
		req.Package = p
	}
	bound := *provided
	bound.Engine = bytes.Clone(provided.Engine)
	controls, roles, execution, err := engine.NativePlanControls(ctx, bound.Capture, bound.Engine)
	if err != nil || !reflect.DeepEqual(execution, e.CommandExecution) || !reflect.DeepEqual(req.Execution, runtimeexec.Policy{}) && !reflect.DeepEqual(req.Execution, execution) {
		return nativePlanInvalid()
	}
	all, sources, err := bound.Capture.executionProjection(ctx, bound.Entry, origin, controls)
	if err != nil {
		return nativePlanInvalid()
	}
	req.Inputs, _ = cloneJSONValue(bound.Capture.selection.Inputs).(map[string]any)
	req.Metadata = map[string]any{"origin_run_id": origin}
	req.Execution = execution
	req.SkillSources = sources
	if req.SkillSources == nil {
		req.SkillSources = map[string]*SkillSource{}
	}
	req.skillInputs = SkillInputIdentities(sources)
	req.nativePlanBinding = &NativePlanBinding{Version: 1, SHA256: bound.ExpectedIdentity}
	if env := bound.Capture.selection.Envelope; env != nil {
		req.actionContracts = env.ApplicationActions
		if env.Package != nil {
			copy := env.Package.Binding
			req.packageBinding = &copy
		}
	}
	parallel, err := bound.Capture.ExecutionCapacity()
	if err != nil {
		return err
	}
	snap, err := snapshotFor(all, *req, roles, parallel)
	if err != nil {
		return err
	}
	run := Run{Version: 1, ID: origin, OriginID: origin, WorkflowRef: req.Ref, NativePlanSHA: bound.ExpectedIdentity}
	if bound.Capture.selection.Envelope != nil {
		admission, ok := engine.(NativePlanAdmissionVerifier)
		if !ok || admission.VerifyNativePlanAdmission(ctx, bound.Capture, bound.Engine, run, snap) != nil {
			return nativePlanInvalid()
		}
	} else if err = engine.VerifyNativePlan(ctx, bound.Capture, bound.Engine, run, snap); err != nil {
		return nativePlanInvalid()
	}
	store := invocationStore(e.Store)
	if store == nil {
		return nativePlanInvalid()
	}
	store.configureNativePlanVerifier(retainedReadPolicy{current: executorPlanVerifier{executor: e, engine: engine}, store: store})
	// An existing controller's configured engine must agree too; a new request
	// cannot replace its trusted verification policy.
	if bound.Capture.selection.Envelope != nil {
		admission, ok := store.currentNativePlanVerifier().(NativePlanAdmissionVerifier)
		if !ok || admission.VerifyNativePlanAdmission(ctx, bound.Capture, bound.Engine, run, snap) != nil {
			return nativePlanInvalid()
		}
	} else {
		if err = store.currentNativePlanVerifier().VerifyNativePlan(ctx, bound.Capture, bound.Engine, run, snap); err != nil {
			return nativePlanInvalid()
		}
	}
	if err := e.realizeNativePlanCapacity(bound.Capture); err != nil {
		return err
	}
	e.MaxParallel = parallel
	// Bind only engine-derived roles on this private execution copy. The ambient
	// controller and workspace default remain unchanged for concurrent requests.
	if bound.Capture.selection.NativeRole != "" {
		if err := e.bindRoles(roles); err != nil {
			return err
		}
	}
	req.NativePlan = &bound
	e.nativePlan = &bound
	req.nativePlanBinding = nil // Real owned bundles are staged only after preflight.
	return nil
}

func (e *Executor) loadNativePlan(ctx context.Context, ref string) (map[string]*Workflow, error) {
	if e.nativePlan == nil {
		return e.Load(ref)
	}
	engine, ok := e.Agents.(interface {
		AdmitNativeTask(*AgentDefinition) (*AgentDefinition, error)
		AdmitNativeOutput(*AgentOutputContract) error
	})
	if !ok {
		return nil, nativePlanInvalid()
	}
	return e.loadCaptured(ctx, e.nativePlan.Capture, ref, engine.AdmitNativeTask, engine.AdmitNativeOutput)
}

func (e *Executor) stageExecutionNativePlan(ctx context.Context, req *RunRequest) error {
	if req.NativePlan == nil || req.nativePlanBinding != nil {
		return nil
	}
	store := invocationStore(e.Store)
	if store == nil {
		return nativePlanInvalid()
	}
	binding, err := store.stageNativePlan(ctx, nativeString(req.Metadata, "origin_run_id"), req.NativePlan.ExpectedIdentity, req.NativePlan.Entry, req.NativePlan.Capture, req.NativePlan.Engine)
	if err != nil {
		return err
	}
	req.nativePlanBinding = binding
	return nil
}

func (e *Executor) verifyExecutionNativePlan(ctx context.Context, run *Run, snap Snapshot, req RunRequest) error {
	if req.NativePlan == nil {
		if snap.NativePlan != nil || run.NativePlanSHA != "" {
			return nativePlanInvalid()
		}
		return nil
	}
	engine, ok := e.Agents.(NativePlanEngine)
	if !ok || e.checkCapturedNativePlanEnvelope(req.NativePlan.Capture) != nil {
		return nativePlanInvalid()
	}
	return engine.VerifyNativePlan(ctx, req.NativePlan.Capture, req.NativePlan.Engine, *run, snap)
}

// ReadNativePlanExecution returns owned comparison inputs for engine bootstrap.
// It never verifies execution or queues a run; the restored actual engine must
// still verify the complete family before any recovery or execution mutation.
func (s *SQLiteStore) ReadNativePlanExecution(ctx context.Context, id, expected string) (*NativePlanExecution, error) {
	if len(expected) != 64 || !hexID(expected) {
		return nil, nativePlanInvalid()
	}
	_, _, origin, err := s.loadNativePlanCheckpoint(ctx, id)
	if err != nil {
		return nil, err
	}
	run, snap, rootOrigin, err := s.loadNativePlanCheckpoint(ctx, origin)
	if err != nil || rootOrigin != origin || snap.NativePlan == nil || run.NativePlanSHA != expected || snap.NativePlan.SHA256 != expected {
		return nil, nativePlanInvalid()
	}
	capture, record, err := s.restoreNativePlan(ctx, snap.NativePlan)
	if err != nil {
		return nil, err
	}
	return &NativePlanExecution{ExpectedIdentity: expected, Entry: record.Entry, Capture: capture, Engine: record.Engine}, nil
}

func (e *Executor) checkCapturedNativePlanEnvelope(c *NativePlanCapture) error {
	if c == nil || e.WorkspaceDir != c.selection.Workspace || e.standardNativePlanEnvelope(c) != nil {
		return nativePlanInvalid()
	}
	env := c.selection.Envelope
	if env == nil {
		if e.Actions != nil || e.ActionFactory != nil {
			return nativePlanInvalid()
		}
		return nil
	}
	if e.Boundary == nil {
		if env.BoundaryIdentity != "" {
			return nativePlanInvalid()
		}
		return nil
	}
	identity, ok := e.Boundary.(interface{ NativePlanBoundaryIdentity() string })
	if !ok || env.BoundaryIdentity == "" || identity.NativePlanBoundaryIdentity() != env.BoundaryIdentity {
		return nativePlanInvalid()
	}
	return nil
}
