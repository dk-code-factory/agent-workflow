package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// These coordinates come only from executeJobOnce. No action, attempt or
// capability is manufactured to prepare a resident job's immutable source.
type jobSourceCoordinate struct {
	run, workflow, job string
	iteration          int
}

type jobCapturedSource struct {
	coordinate     jobSourceCoordinate
	implementation json.RawMessage
	owner          context.Context
	cancel         context.CancelFunc
	pin            *jobSourcePin
}

// A pin identifies immutable inputs, not a reusable ownership observation.
// The family below belongs only to one physical launch and is discarded after
// its final create fence; it is never stored on the job scope or service.
type jobSourcePin struct {
	coordinate            jobSourceCoordinate
	root, capture, native string
	source                AssetBundle
	handle                *runtimeexec.CapturedSource
}

type jobSourceLaunchRead struct {
	store     *SQLiteStore
	family    *helperIdentityFamilyRead
	admission string
	owner     context.Context
	capture   *NativePlanCapture
	snapshot  Snapshot
	pin       *jobSourcePin
}

func sharedStructuredJob(job Job) bool {
	if job.Container == nil {
		return false
	}
	for _, step := range containerContractSteps(job.Steps) {
		if step.Protocol == ContainerActionV1 && !isDockerStep(step) {
			return true
		}
	}
	return false
}

// The interpreter's current repeat number is not persisted before the job
// returns. Keep that trusted coordinate, with only source-declared bounds; the
// subsequent actual capability must match it rather than infer SQL ownership.
func jobSourceIterationFits(job Job, iteration int) bool {
	if iteration < initialJobIteration {
		return false
	}
	if job.Repeat == nil {
		return iteration == initialJobIteration
	}
	return job.Repeat.MaxAttemptsExpression != "" || iteration <= job.Repeat.MaxAttempts
}

// Only actual installed dispatcher bindings require this job-launch resource.
// Check the owned package before the capture: losing native execution cannot
// turn an installed job into a generic native compatibility launch.
func (e *Executor) installedSourceMountRequired() bool {
	if e.packageBinding != nil && e.packageBinding.Dispatch != nil {
		return true
	}
	if e.nativePlan == nil || e.nativePlan.Capture == nil {
		return false
	}
	envelope := e.nativePlan.Capture.selection.Envelope
	return envelope != nil && envelope.Package != nil && envelope.Package.Binding.Dispatch != nil
}

func (e *Executor) newJobCapturedSource(ctx context.Context, req RunRequest, id string, job Job) (*jobCapturedSource, error) {
	if !sharedStructuredJob(job) || !e.installedSourceMountRequired() {
		return nil, nil // Preserve legacy and generic native launch shapes.
	}
	if req.nativePlanBinding == nil || e.nativePlan == nil || e.nativePlan.Capture == nil {
		return nil, nativePlanInvalid() // Installed jobs cannot downgrade.
	}
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	store := invocationStore(e.Store)
	canonical, err := CanonicalLocalRef(req.Ref)
	if err != nil || canonical != req.Ref || req.runID == "" || id == "" || !jobSourceIterationFits(job, req.iteration) || !ok || f.owner == "" || f.generation <= 0 || store == nil || job.Container.Implementation == nil {
		return nil, fmt.Errorf("captured job source requires admitted job ownership")
	}
	implementation, err := json.Marshal(job.Container.Implementation)
	if err != nil {
		return nil, err
	}
	// No invocation exists yet. This is only the actual executor/store fence;
	// the later physical operation supplies its independently admitted binding.
	owner, cancel := context.WithCancel(runtimeexec.WithBinding(ctx, runtimeexec.Binding{Journal: store, Dir: store.Dir, RunID: f.id, Owner: f.owner, Generation: f.generation}))
	return &jobCapturedSource{coordinate: jobSourceCoordinate{req.runID, canonical, id, req.iteration}, implementation: implementation, owner: owner, cancel: cancel}, nil
}

func (p *jobCapturedSource) checkImplementation(implementation *ContainerImplementation) error {
	actual, err := json.Marshal(implementation)
	if err != nil || !bytes.Equal(actual, p.implementation) {
		return fmt.Errorf("captured job source implementation differs")
	}
	return nil
}

func (p *jobCapturedSource) close() error {
	if p == nil {
		return nil
	}
	p.cancel()
	if p.pin != nil {
		return p.pin.handle.Close()
	}
	return nil
}

func (p *jobCapturedSource) prepare(ctx context.Context, e *Executor) (*jobSourceLaunchRead, error) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.owner, cancel)
	defer func() { stop(); cancel() }()
	if err := p.owner.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	b, bound := runtimeexec.BindingFrom(ctx)
	owner, ownerBound := runtimeexec.BindingFrom(p.owner)
	if !ok || !bound || !ownerBound || f.owner == "" || b.RunID != f.id || b.Generation != f.generation || b.Owner != f.owner || b.RunID != owner.RunID || b.Generation != owner.Generation || b.Owner != owner.Owner {
		return nil, fmt.Errorf("captured job source runtime ownership differs")
	}
	store := invocationStore(e.Store)
	if store == nil || b.Dir != store.Dir || owner.Dir != store.Dir {
		return nil, nativePlanInvalid()
	}
	family, err := store.newHelperIdentityFamily(ctx, p.coordinate.run, f.id)
	if err != nil {
		return nil, err
	}
	view := &verifiedNativePlanRead{id: p.coordinate.run, identity: family}
	_, _, execution, err := e.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	if err = family.complete(ctx); err != nil {
		return nil, err
	}
	// Decode the exact bytes that passed the full verifier, never a preliminary
	// SELECT or a verifier callback's possibly aliased graph (including ABA).
	row := family.rows[p.coordinate.run]
	run, snap, err := decodeNativePlanCheckpoint(row.record, row.snapshot, row.generation, row.owner, true)
	if err != nil || run == nil || run.ID != p.coordinate.run || run.WorkflowRef != p.coordinate.workflow || execution == nil || execution.Capture == nil || snap.NativePlan == nil || snap.NativePlan.Source == nil || run.NativePlanSHA != execution.ExpectedIdentity || snap.NativePlan.SHA256 != execution.ExpectedIdentity || run.OriginID != family.origin {
		return nil, nativePlanInvalid()
	}
	if err = e.checkCapturedNativePlanEnvelope(execution.Capture); err != nil {
		return nil, err
	}
	workflow := snap.Definitions[p.coordinate.workflow]
	if workflow == nil {
		return nil, nativePlanInvalid()
	}
	job, exists := workflow.Jobs[p.coordinate.job]
	if !exists || !sharedStructuredJob(job) || job.Uses != "" || job.Container.Implementation == nil || !jobSourceIterationFits(job, p.coordinate.iteration) {
		return nil, nativePlanInvalid()
	}
	implementation, err := json.Marshal(job.Container.Implementation)
	if err != nil || !bytes.Equal(implementation, p.implementation) {
		return nil, fmt.Errorf("captured job source implementation differs")
	}
	// Retain the original declaration and independently compare its helper tree.
	original, exists := execution.Capture.ReadFile(p.coordinate.workflow)
	if !exists {
		return nil, nativePlanInvalid()
	}
	authored, err := Parse(original)
	if err != nil || authored.Jobs[p.coordinate.job].Container == nil {
		return nil, nativePlanInvalid()
	}
	declared := authored.Jobs[p.coordinate.job]
	files, err := execution.Capture.capturedHelperFiles(p.coordinate.workflow, declared.Container.Files)
	bundle := job.Container.Implementation.Bundle
	if err != nil || bundle == nil || bundle.OriginID != family.origin || !reflect.DeepEqual(declared.Container.Files, job.Container.Files) {
		return nil, nativePlanInvalid()
	}
	actual := append([]HelperFile(nil), bundle.Files...)
	sort.Slice(actual, func(i, j int) bool { return actual[i].Path < actual[j].Path })
	if len(files) == 0 || bundle.ID != actionHash(files) || !reflect.DeepEqual(files, actual) {
		return nil, nativePlanInvalid()
	}
	source := snap.NativePlan.Source
	manifest := execution.Capture.SourceManifest()
	entries, err := source.ManifestEntries()
	if err != nil || manifest == nil || source.OriginID != family.origin || source.Version != manifest.Version || source.ID != manifest.ID || !reflect.DeepEqual(entries, manifest.Entries) {
		return nil, nativePlanInvalid()
	}
	rootRow := family.rows[family.origin]
	root, rootSnap, err := decodeNativePlanCheckpoint(rootRow.record, rootRow.snapshot, rootRow.generation, rootRow.owner, true)
	if err != nil || root == nil || root.ID != family.origin || root.OriginID != root.ID {
		return nil, nativePlanInvalid()
	}
	projection, err := store.dispatchProjection(ctx, root, rootSnap)
	if err != nil {
		return nil, err
	}
	pin := &jobSourcePin{coordinate: p.coordinate, root: family.origin, capture: execution.Capture.Identity(), native: execution.ExpectedIdentity,
		source: AssetBundle{Version: source.Version, OriginID: source.OriginID, ID: source.ID, Entries: append([]AssetEntry(nil), entries...)}}
	read := &jobSourceLaunchRead{store: store, family: family, admission: projection.Provenance.AdmissionRequestID(), owner: p.owner, capture: execution.Capture, snapshot: snap, pin: pin}
	if err = read.check(ctx); err != nil {
		return nil, err
	}
	directory, err := store.assetBundleDirectory(&pin.source)
	if err != nil {
		return nil, err
	}
	handle, err := runtimeexec.OpenCapturedSource(ctx, p.owner, filepath.Join(directory, "files"))
	if err != nil {
		return nil, err
	}
	pin.handle = handle
	if err = read.check(ctx); err != nil {
		return nil, errors.Join(err, handle.Close())
	}
	return read, nil
}

// This is a fresh same-observation fence, not a new family cache. Filesystem
// verification uses the operation context and the original independent second
// payload read/hash; no Background AssetBundlePath wrapper or ctime shortcut.
func (r *jobSourceLaunchRead) check(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(r.owner, cancel)
	defer func() { stop(); cancel() }()
	if err := r.owner.Err(); err != nil {
		return err
	}
	directory, err := r.store.assetBundleDirectory(&r.pin.source)
	if err != nil {
		return err
	}
	if err = verifyAssetBundleDirectoryRead(ctx, directory, &r.pin.source, &ownedAssetBundleRead{}); err != nil {
		return err
	}
	if r.pin.handle != nil {
		if err = r.pin.handle.Check(ctx); err != nil {
			return err
		}
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var admitted string
	if err = tx.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", r.admission).Scan(&admitted); err != nil {
		return err
	}
	if admitted != r.pin.root {
		return fmt.Errorf("captured job source admission differs")
	}
	if err = r.family.checkRows(ctx, tx); err != nil {
		return err
	}
	if err = checkFence(ctx, tx); err != nil {
		return err
	}
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || f.owner == "" {
		return fmt.Errorf("captured job source requires current ownership")
	}
	var finalizing bool
	if err = tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", f.id, f.generation).Scan(&finalizing); err != nil {
		return err
	}
	if finalizing {
		return fmt.Errorf("captured job source owner is finalizing")
	}
	if err = checkEffectAdmission(ctx, tx, f.id); err != nil {
		return err
	}
	if err := r.owner.Err(); err != nil {
		return err
	}
	return ctx.Err()
}
