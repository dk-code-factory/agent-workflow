package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// This closed metadata contains no source bytes, host path or execution grant.
type HelperSourceMountEvidence struct {
	Version            int                 `json:"version"`
	Kind               string              `json:"kind"`
	ExecutionAuthority string              `json:"execution_authority"`
	CurrentRun         *HelperCurrentRun   `json:"current_run"`
	CaptureIdentity    string              `json:"capture_identity"`
	SourceManifest     *AssetBundle        `json:"source_manifest"`
	HelperCapture      HelperSourceCapture `json:"helper_capture"`
	SourceMount        HelperSourceMount   `json:"source_mount"`
}

type HelperSourceMount struct {
	Version     int    `json:"version"`
	MountRoot   string `json:"mount_root"`
	OriginRunID string `json:"origin_run_id"`
	BundleID    string `json:"bundle_id"`
	Mapping     string `json:"mapping"`
}

func decodeHelperSourceMount(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_source_mount_v1" {
		return fmt.Errorf("source mount accepts only operation")
	}
	return nil
}

type helperSourceObservation struct {
	current  *HelperCurrentRun
	capture  *NativePlanCapture
	snapshot Snapshot
	launch   *jobSourceLaunchRead
}

// No physical action row is invented or required: genuine bindings precedes
// AdmitAction. Invocation/phase are the engine's actual capability coordinates.
func (s *taskStateService) observeHelperSource(ctx context.Context, invocation *helperInvocation) (*helperSourceObservation, error) {
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || f.owner == "" || invocation == nil || s.executor == nil {
		return nil, fmt.Errorf("source mount requires current helper ownership")
	}
	family, err := s.store.newHelperIdentityFamily(ctx, invocation.action.RunID, f.id)
	if err != nil {
		return nil, err
	}
	view := &verifiedNativePlanRead{id: invocation.action.RunID, identity: family}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	current, err := s.store.currentHelperRunObserved(ctx, invocation, family)
	if err != nil {
		return nil, err
	}
	row := family.rows[view.id]
	run, snap, err := decodeNativePlanCheckpoint(row.record, row.snapshot, row.generation, row.owner, true)
	if err != nil || run == nil || bound == nil || bound.Capture == nil || snap.NativePlan == nil || snap.NativePlan.Source == nil || run.ID != current.OriginalAction.RunID || run.OriginID != current.RootRunID || run.NativePlanSHA != current.NativePlanIdentity || bound.ExpectedIdentity != current.NativePlanIdentity {
		return nil, nativePlanInvalid()
	}
	if err = s.executor.checkCapturedNativePlanEnvelope(bound.Capture); err != nil {
		return nil, err
	}
	source := snap.NativePlan.Source
	entries, err := source.ManifestEntries()
	manifest := bound.Capture.SourceManifest()
	if err != nil || manifest == nil || source.OriginID != current.RootRunID || source.Version != manifest.Version || source.ID != manifest.ID || !reflect.DeepEqual(entries, manifest.Entries) {
		return nil, nativePlanInvalid()
	}
	pin := &jobSourcePin{coordinate: jobSourceCoordinate{run.ID, run.WorkflowRef, invocation.action.JobID, invocation.action.Iteration}, root: current.RootRunID, capture: bound.Capture.Identity(), native: bound.ExpectedIdentity, source: AssetBundle{Version: source.Version, OriginID: source.OriginID, ID: source.ID, Entries: append([]AssetEntry(nil), entries...)}}
	launch := &jobSourceLaunchRead{store: s.store, family: family, admission: current.Provenance.AdmissionRequestID(), owner: ctx, pin: pin}
	if err = launch.check(ctx); err != nil {
		return nil, err
	}
	return &helperSourceObservation{current: current, capture: bound.Capture, snapshot: snap, launch: launch}, nil
}

func (v *helperSourceObservation) metadata(ctx context.Context) (*HelperSourceMountEvidence, error) {
	// Factor only the old pure metadata builder, before its byte-complement
	// sizing. The original full source operation retains its exact 1MiB refusal.
	closure, err := helperSourceMountMetadata(ctx, v.current, v.capture, v.snapshot)
	if err != nil {
		return nil, err
	}
	out := &HelperSourceMountEvidence{Version: 1, Kind: "helper-source-mount-v1", ExecutionAuthority: "none", CurrentRun: v.current, CaptureIdentity: v.capture.Identity(), SourceManifest: closure.SourceManifest, HelperCapture: closure.HelperCapture,
		SourceMount: HelperSourceMount{Version: 1, MountRoot: process.CapturedSourceMount, OriginRunID: v.current.RootRunID, BundleID: v.launch.pin.source.ID, Mapping: "identity-relative-v1"}}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > 1<<20 {
		return nil, fmt.Errorf("source mount exceeds protocol limit")
	}
	return out, ctx.Err()
}

// Only the new mount metadata supports existing structural helper steps.
// The old source-v1 direct selector is deliberately unchanged.
func helperSourceMountMetadata(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture, snap Snapshot) (*HelperSourceClosureEvidence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if current == nil || capture == nil {
		return nil, nativePlanInvalid()
	}
	ref := current.OriginalAction.Workflow
	raw, ok := capture.ReadFile(ref)
	if !ok {
		return nil, nativePlanInvalid()
	}
	original, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	job, ok := original.Jobs[current.OriginalAction.JobID]
	if !ok || job.Uses != "" || job.ForEach != nil || !jobSourceIterationFits(job, current.OriginalAction.Iteration) || snap.Definitions[ref] == nil {
		return nil, nativePlanInvalid()
	}
	retained, ok := snap.Definitions[ref].Jobs[current.OriginalAction.JobID]
	if !ok {
		return nil, nativePlanInvalid()
	}
	authoredSteps, retainedSteps := FlattenSteps(job.Steps), FlattenSteps(retained.Steps)
	index, retainedIndex := -1, -1
	for i, step := range authoredSteps {
		if step.ID == current.OriginalAction.StepID {
			if index != -1 {
				return nil, nativePlanInvalid()
			}
			index = i
		}
	}
	for i, step := range retainedSteps {
		if step.ID == current.OriginalAction.StepID {
			if retainedIndex != -1 {
				return nil, nativePlanInvalid()
			}
			retainedIndex = i
		}
	}
	if index < 0 || index != retainedIndex {
		return nil, nativePlanInvalid()
	}
	authored, admitted := authoredSteps[index], retainedSteps[index]
	if authored.Protocol != ContainerActionV1 || admitted.Protocol != ContainerActionV1 || authored.ID != admitted.ID || isDockerStep(authored) != isDockerStep(admitted) {
		return nil, nativePlanInvalid()
	}
	declarations, implementation := authored.Files, admitted.ContainerImplementation
	if !isDockerStep(authored) {
		if job.Container == nil || retained.Container == nil || !reflect.DeepEqual(job.Container.Files, retained.Container.Files) {
			return nil, nativePlanInvalid()
		}
		declarations, implementation = job.Container.Files, retained.Container.Implementation
	} else if !reflect.DeepEqual(authored.Files, admitted.Files) {
		return nil, nativePlanInvalid()
	}
	if len(declarations) == 0 || implementation == nil || implementation.Bundle == nil || implementation.Bundle.OriginID != current.RootRunID {
		return nil, nativePlanInvalid()
	}
	out, err := helperSourceMetadataFromBundle(current, capture, ref, declarations, implementation.Bundle)
	if err != nil {
		return nil, err
	}
	return out, ctx.Err()
}

func sameSourcePin(a, b *jobSourcePin) bool {
	return a != nil && b != nil && a.coordinate == b.coordinate && a.root == b.root && a.capture == b.capture && a.native == b.native && reflect.DeepEqual(a.source, b.source)
}

type helperSourceAssociation struct {
	session    *runtimeexec.ContainerSession
	pin        *jobSourcePin
	invocation helperInvocation
	owner      executionFence
}

type helperSourceLaunchKey struct{}

// Created only by the actual container hook, never from wire/caller flags.
// Each capability owns its own association even when its service is shared.
type helperSourceLaunch struct {
	service        *taskStateService
	capability     *taskStateCapability
	invocation     helperInvocation
	implementation *ContainerImplementation
	revoke         func()
	owned          *jobSourcePin
	closeOnce      sync.Once
}

// The resident job's just-completed request-local proof also supplies pure
// metadata sizing before create. No successful observation survives launch.
func (h *helperSourceLaunch) prepareResident(ctx context.Context, read *jobSourceLaunchRead) error {
	h.capability.mu.Lock()
	defer h.capability.mu.Unlock()
	c := h.capability
	if c.revoked || c.ctx.Err() != nil || c.invocation == nil || *c.invocation != h.invocation || c.source != nil || read == nil || read.capture == nil {
		return fmt.Errorf("inactive resident source preparation")
	}
	current, err := h.service.store.currentHelperRunObserved(ctx, c.invocation, read.family)
	if err != nil {
		return err
	}
	coordinate := jobSourceCoordinate{current.OriginalAction.RunID, current.OriginalAction.Workflow, current.OriginalAction.JobID, current.OriginalAction.Iteration}
	if coordinate != read.pin.coordinate || current.RootRunID != read.pin.root || current.NativePlanIdentity != read.pin.native || read.capture.Identity() != read.pin.capture {
		return fmt.Errorf("resident source preparation coordinate differs")
	}
	v := &helperSourceObservation{current: current, capture: read.capture, snapshot: read.snapshot, launch: read}
	if err = h.checkSelection(v); err != nil {
		return err
	}
	if _, err = v.metadata(ctx); err != nil {
		return err
	}
	return read.check(ctx)
}

func (h *helperSourceLaunch) prepare(ctx context.Context) (*jobSourcePin, error) {
	h.capability.mu.Lock()
	defer h.capability.mu.Unlock()
	if h.capability.revoked || h.capability.ctx.Err() != nil || h.capability.source != nil || h.capability.invocation == nil || *h.capability.invocation != h.invocation || h.owned != nil {
		return nil, fmt.Errorf("inactive or already linked source capability")
	}
	v, err := h.service.observeHelperSource(ctx, h.capability.invocation)
	if err != nil {
		return nil, err
	}
	if err = h.checkSelection(v); err != nil {
		return nil, err
	}
	if _, err = v.metadata(ctx); err != nil {
		return nil, err
	}
	pin := v.launch.pin
	directory, err := h.service.store.assetBundleDirectory(&pin.source)
	if err != nil {
		return nil, err
	}
	pin.handle, err = runtimeexec.OpenCapturedSource(ctx, h.capability.ctx, filepath.Join(directory, "files"))
	if err != nil {
		return nil, err
	}
	v.launch.owner = h.capability.ctx
	if err = v.launch.check(ctx); err != nil {
		return nil, errors.Join(err, pin.handle.Close())
	}
	h.owned = pin
	return pin, nil
}

func (h *helperSourceLaunch) checkSelection(v *helperSourceObservation) error {
	w := v.snapshot.Definitions[v.current.OriginalAction.Workflow]
	if w == nil {
		return nativePlanInvalid()
	}
	job, ok := w.Jobs[v.current.OriginalAction.JobID]
	if !ok || !jobSourceIterationFits(job, v.current.OriginalAction.Iteration) {
		return nativePlanInvalid()
	}
	matches := 0
	for _, step := range containerContractSteps(job.Steps) {
		if step.ID != v.current.OriginalAction.StepID {
			continue
		}
		matches++
		p := step.ContainerImplementation
		if !isDockerStep(step) && job.Container != nil {
			p = job.Container.Implementation
		}
		if step.Protocol != ContainerActionV1 || p == nil || !reflect.DeepEqual(p, h.implementation) {
			return nativePlanInvalid()
		}
	}
	if matches != 1 {
		return nativePlanInvalid()
	}
	return nil
}

func (h *helperSourceLaunch) link(ctx context.Context, session *runtimeexec.ContainerSession, pin *jobSourcePin) error {
	h.capability.mu.Lock()
	defer h.capability.mu.Unlock()
	c := h.capability
	if c.revoked || c.ctx.Err() != nil || c.invocation == nil || *c.invocation != h.invocation || c.source != nil {
		return fmt.Errorf("inactive or already linked source capability")
	}
	f, err := h.authenticateSession(ctx, session, pin)
	if err != nil {
		return err
	}
	c.source = &helperSourceAssociation{session: session, pin: pin, invocation: *c.invocation, owner: f}
	return nil
}

// Caller holds the actual capability lock. Every physical link/Exec check
// restores a fresh full proof; the retained association itself grants no lease.
func (h *helperSourceLaunch) authenticateSession(ctx context.Context, session *runtimeexec.ContainerSession, pin *jobSourcePin) (executionFence, error) {
	c := h.capability
	v, err := h.service.observeHelperSource(ctx, c.invocation)
	if err != nil {
		return executionFence{}, err
	}
	if err = h.checkSelection(v); err != nil {
		return executionFence{}, err
	}
	if !sameSourcePin(v.launch.pin, pin) {
		return executionFence{}, fmt.Errorf("source capability launch binding differs")
	}
	if _, err = v.metadata(ctx); err != nil {
		return executionFence{}, err
	}
	if session == nil || session.Owner.Selection == nil || !reflect.DeepEqual(*session.Owner.Selection, h.implementation.Selection) {
		return executionFence{}, fmt.Errorf("source capability runtime selection differs")
	}
	if err = session.CheckCapturedSource(ctx, pin.handle); err != nil {
		return executionFence{}, err
	}
	v.launch.pin.handle = pin.handle
	v.launch.owner = c.ctx
	if err = v.launch.check(ctx); err != nil {
		return executionFence{}, err
	}
	if c.ctx.Err() != nil {
		return executionFence{}, c.ctx.Err()
	}
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || f.owner == "" {
		return executionFence{}, nativePlanInvalid()
	}
	return f, nil
}

// Revoke joins the per-capability lock held by every reader before releasing
// the independent hook's handle. Resident handles belong only to scope.close.
func (h *helperSourceLaunch) close() error {
	if h == nil {
		return nil
	}
	h.closeOnce.Do(h.revoke)
	if h.owned != nil {
		return h.owned.handle.Close()
	}
	return nil
}

func (s *taskStateService) readHelperSourceMount(ctx context.Context, c *taskStateCapability) (*HelperSourceMountEvidence, error) {
	association := c.source
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || association == nil || c.invocation == nil || *c.invocation != association.invocation || f != association.owner {
		return nil, fmt.Errorf("source mount requires actual capability launch association")
	}
	if err := association.session.CheckCapturedSource(ctx, association.pin.handle); err != nil {
		return nil, err
	}
	v, err := s.observeHelperSource(ctx, c.invocation)
	if err != nil {
		return nil, err
	}
	if !sameSourcePin(v.launch.pin, association.pin) {
		return nil, fmt.Errorf("source mount original binding changed")
	}
	out, err := v.metadata(ctx)
	if err != nil {
		return nil, err
	}
	if err = s.store.VerifyHelperBundle(out.HelperCapture.Bundle); err != nil {
		return nil, err
	}
	// A completely fresh final proof independently restores installed/current
	// policy, original source, all required family members and current owner.
	after, err := s.observeHelperSource(ctx, c.invocation)
	if err != nil {
		return nil, err
	}
	if *after.current != *v.current || !sameSourcePin(after.launch.pin, association.pin) {
		return nil, fmt.Errorf("source mount changed during observation")
	}
	after.launch.pin.handle = association.pin.handle
	after.launch.owner = c.ctx
	if err = after.launch.check(ctx); err != nil {
		return nil, err
	}
	if err = association.session.CheckCapturedSource(ctx, association.pin.handle); err != nil {
		return nil, err
	}
	return out, ctx.Err()
}

func (h *helperSourceLaunch) linkResident(ctx context.Context, session *runtimeexec.ContainerSession, pin *jobSourcePin) error {
	h.capability.mu.Lock()
	c := h.capability
	linked := c.source
	if c.revoked || c.ctx.Err() != nil || c.invocation == nil || *c.invocation != h.invocation {
		h.capability.mu.Unlock()
		return fmt.Errorf("inactive resident source capability")
	}
	if linked != nil {
		// Only the initial start just performed this same hook's one-time link.
		// A fresh execute capability starts empty and authenticates below.
		defer c.mu.Unlock()
		if linked.session != session || linked.pin != pin || linked.invocation != *c.invocation {
			return fmt.Errorf("resident source capability assigned elsewhere")
		}
		owner, err := h.authenticateSession(ctx, session, pin)
		if err != nil {
			return err
		}
		if owner != linked.owner {
			return fmt.Errorf("resident source owner changed")
		}
		return nil
	}
	c.mu.Unlock()
	return h.link(ctx, session, pin)
}
