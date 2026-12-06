package workflows

import (
	"context"
	"fmt"
	"time"
)

const RunStatusQueued = "queued"

// Prepare validates and persists a queued run before acknowledging admission.
// Controller admission resolves credentials separately from the snapshot.
func (e *Executor) Prepare(ctx context.Context, req RunRequest) (*Run, error) {
	req.callerDeadline = originalCallerDeadline(ctx)
	copy := *e
	e = &copy
	runID := randomID()
	e.bundleOrigin = runID
	req.runID = runID
	if err := e.prepareNativePlan(ctx, &req, runID); err != nil {
		return nil, err
	}
	if err := e.pinExecution(ctx); err != nil {
		return nil, err
	}
	req.Execution = e.CommandExecution

	journal, ok := e.Store.(Journal)
	if !ok {
		return nil, fmt.Errorf("durable store required")
	}
	if err := e.pinPackage(ctx, req.Package); err != nil {
		return nil, err
	}
	if e.packageBinding != nil && req.Ref != e.packageBinding.Workflow {
		return nil, fmt.Errorf("package workflow binding changed")
	}
	req.packageBinding = e.packageBinding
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
	req.actionContracts = e.actionContracts
	ref, _ := CanonicalLocalRef(req.Ref)
	if _, err = resolveInputs(all[ref].On.WorkflowCall, req.Inputs, req.Secrets); err != nil {
		return nil, err
	}
	if req.Metadata == nil {
		req.Metadata = map[string]any{}
	}
	req.Metadata["origin_run_id"] = runID
	if err := admitTaskGroup(&req); err != nil {
		return nil, err
	}
	if err := e.stageExecutionNativePlan(ctx, &req); err != nil {
		return nil, err
	}
	snap, err := snapshotFor(all, req, e.Roles, e.MaxParallel)
	if err != nil {
		return nil, err
	}
	run := &Run{OriginID: runID, Version: 1, ID: runID, WorkflowRef: ref, Status: RunStatusQueued, StartedAt: time.Now().UTC(), Jobs: map[string]JobExecution{}}
	if req.nativePlanBinding != nil {
		run.NativePlanSHA = req.nativePlanBinding.SHA256
	}
	if err := e.stageNativePlanOccurrence(ctx, *run, &snap); err != nil {
		return nil, err
	}
	if err := e.verifyExecutionNativePlan(ctx, run, snap, req); err != nil {
		return nil, err
	}
	return run, (redactedStore{Journal: journal, secrets: e.redactions(req.Secrets)}).Admit(ctx, run, snap)
}
