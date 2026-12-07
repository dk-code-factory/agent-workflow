package workflows

import (
	"bytes"
	"context"
	"fmt"
	"reflect"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

// NativePlanCapture owns classified immutable bytes and JSON inputs. It carries
// no execution authority, source reader, store, provider or engine attestation.
type NativePlanCapture struct {
	sources       []NativePlanSource
	selection     NativePlanSelection
	bundle        *AssetBundle
	files         map[string][]byte
	ownedIdentity string
}

// NativePlanRecord is a private-storage payload, not an admission assertion.
// Restore always validates bytes/classification and recomputes its identity.
// Callers must bind engine/policy separately and retain it in owned storage.
type NativePlanRecord struct {
	Version   int                 `json:"version"`
	Identity  string              `json:"identity"`
	Sources   []NativePlanSource  `json:"sources"`
	Selection NativePlanSelection `json:"selection"`
}

func CaptureNativePlan(ctx context.Context, sources []NativePlanSource, options ...NativePlanSelection) (*NativePlanCapture, error) {
	selection, err := nativePlanSelection(options)
	if err != nil {
		return nil, err
	}
	if len(sources) > MaxHelperFiles {
		return nil, fmt.Errorf("invalid_sources")
	}
	sources = append([]NativePlanSource(nil), sources...)
	inputs := make([]AssetInput, len(sources))
	var total int64
	for i, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if int64(len(source.Input.Data)) > MaxHelperBytes-total {
			return nil, fmt.Errorf("invalid_sources")
		}
		total += int64(len(source.Input.Data))
		if source.Classification != "nonsecret" {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		if nativePlanCredentialMaterial([]string{source.Input.Path, string(source.Input.Data)}) {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		inputs[i] = source.Input
		inputs[i].Data = append([]byte(nil), source.Input.Data...)
		sources[i].Input = inputs[i]
	}
	bundle, files, _, err := describeOwnedNativePlanSource(ctx, inputs)
	if err != nil {
		return nil, nativePlanCaptureError(err)
	}
	return &NativePlanCapture{sources: sources, selection: selection, bundle: bundle, files: files, ownedIdentity: actionHash([]any{bundle.ID, selection})}, nil
}

// RevalidateOwned reconstructs a fresh opaque capture from constructor-owned
// immutable bytes. Every classification, credential, metadata and byte-digest
// check runs again; no successful verification or execution authority is kept.
// Only internal immutable buffers are shared. Public records and file reads
// remain detached, and physical currentness belongs to the caller's fresh gate.
func (c *NativePlanCapture) RevalidateOwned(ctx context.Context) (*NativePlanCapture, error) {
	if c == nil || c.bundle == nil || c.files == nil || c.ownedIdentity == "" {
		return nil, fmt.Errorf("invalid_capture_record")
	}
	// The private clirunner route retains the original public inspector's source
	// preflight precedence before selection materialization. This is repeated,
	// not inferred from a prior successful capture.
	if len(c.sources) > MaxHelperFiles {
		return nil, fmt.Errorf("source_limit")
	}
	var preflightTotal int64
	for _, source := range c.sources {
		if source.Classification != "nonsecret" {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		if int64(len(source.Input.Data)) > MaxHelperBytes-preflightTotal {
			return nil, fmt.Errorf("source_limit")
		}
		preflightTotal += int64(len(source.Input.Data))
	}
	selection, err := nativePlanSelection([]NativePlanSelection{c.selection})
	if err != nil {
		return nil, err
	}
	if len(c.sources) > MaxHelperFiles {
		return nil, fmt.Errorf("invalid_sources")
	}
	sources := append([]NativePlanSource(nil), c.sources...)
	inputs := make([]AssetInput, len(sources))
	var total int64
	for i, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if int64(len(source.Input.Data)) > MaxHelperBytes-total {
			return nil, fmt.Errorf("invalid_sources")
		}
		total += int64(len(source.Input.Data))
		if source.Classification != "nonsecret" || nativePlanCredentialMaterial([]string{source.Input.Path, string(source.Input.Data)}) {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		inputs[i] = source.Input
	}
	bundle, files, _, err := describeOwnedNativePlanSource(ctx, inputs)
	if err != nil {
		return nil, nativePlanCaptureError(err)
	}
	if !reflect.DeepEqual(bundle, c.bundle) || len(files) != len(c.files) || c.ownedIdentity != actionHash([]any{bundle.ID, selection}) {
		return nil, fmt.Errorf("capture_identity_changed")
	}
	for name, data := range files {
		original, ok := c.files[name]
		if !ok || !bytes.Equal(data, original) {
			return nil, fmt.Errorf("capture_identity_changed")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &NativePlanCapture{sources: sources, selection: selection, bundle: bundle, files: files, ownedIdentity: c.ownedIdentity}, nil
}

// SourcePaths returns only detached scalar paths in original capture order.
// A nil or zero capture has no paths. No buffer, map or authority is exposed.
func (c *NativePlanCapture) SourcePaths() []string {
	if c == nil || len(c.sources) == 0 {
		return nil
	}
	paths := make([]string, len(c.sources))
	for i, source := range c.sources {
		paths[i] = source.Input.Path
	}
	return paths
}

func (c *NativePlanCapture) Record() NativePlanRecord {
	if c == nil {
		return NativePlanRecord{}
	}
	sources := append([]NativePlanSource(nil), c.sources...)
	for i := range sources {
		sources[i].Input.Data = append([]byte(nil), sources[i].Input.Data...)
	}
	return NativePlanRecord{Version: 1, Identity: c.Identity(), Sources: sources, Selection: c.Selection()}
}

// Identity describes immutable captured bytes and selection without exporting
// or copying source buffers. It is comparison data, never admission authority.
func (c *NativePlanCapture) Identity() string {
	if c == nil || c.bundle == nil {
		return ""
	}
	return actionHash([]any{c.bundle.ID, c.selection})
}

// Selection returns an independent view; callers cannot mutate the capture.
func (c *NativePlanCapture) Selection() NativePlanSelection {
	if c == nil {
		return NativePlanSelection{}
	}
	selection, _ := nativePlanSelection([]NativePlanSelection{c.selection})
	return selection
}

func RestoreNativePlan(ctx context.Context, record NativePlanRecord) (*NativePlanCapture, error) {
	if record.Version != 1 {
		return nil, fmt.Errorf("invalid_capture_record")
	}
	capture, err := CaptureNativePlan(ctx, record.Sources, record.Selection)
	if err != nil {
		return nil, err
	}
	if capture.Record().Identity != record.Identity {
		return nil, fmt.Errorf("capture_identity_changed")
	}
	return capture, nil
}

func (c *NativePlanCapture) Inspect(ctx context.Context, ref string) (*NativePlan, error) {
	plan, _, err := c.inspectWithInputs(ctx, ref, newNativePlanMaterialization(ctx))
	return plan, err
}

// The resolved root context and every call/default/selector share one request
// allowance. Projection reuses this context instead of resolving defaults again.
func (c *NativePlanCapture) inspectWithInputs(ctx context.Context, ref string, materialization *nativePlanMaterialization) (*NativePlan, map[string]any, error) {
	if c == nil {
		return nil, nil, fmt.Errorf("invalid_capture_record")
	}
	// Parse fresh public views on every call. The capture already owns immutable
	// file bytes; only detached manifests and parsed controls can escape here.
	sources := append([]NativePlanSource(nil), c.sources...)
	bundle, files, err := c.inspectionSource(ctx)
	if err != nil {
		return nil, nil, nativePlanCaptureError(err)
	}
	selection := c.selection
	materialization.inputValues.allowSecretRefs = selection.Envelope != nil
	canonical, err := CanonicalLocalRef(ref)
	if err != nil || canonical != ref {
		return nil, nil, fmt.Errorf("invalid_workflow_reference")
	}
	validation := newNativePlanValidation(ctx)
	closure, err := nativePlanClosure(ctx, files, ref, validation)
	if err != nil {
		return nil, nil, err
	}
	if err := c.validateEnvelope(ctx, ref, closure); err != nil {
		return nil, nil, err
	}
	w := closure[ref]
	resolved, err := materialization.inputValues.resolveRootInputs(w.On.WorkflowCall, selection.Inputs)
	if err != nil {
		return nil, nil, err
	}
	if nativePlanCredentialMaterial(resolved) {
		return nil, nil, fmt.Errorf("input_identity_unverified")
	}
	// Build every capture view from these exact owned/hashed bytes, once.
	for i := range sources {
		sources[i].Input.Data = files[sources[i].Input.Path]
	}
	skills, err := capturedOwnedPlanSkills(ctx, w, resolved, sources, selection)
	if err != nil {
		return nil, nil, err
	}
	materialization.validation = validation
	plan, err := nativePlanOccurrences(ctx, closure, files, ref, resolved, selection.Inputs, skills, selection.Workspace, bundle, materialization, selection.Envelope != nil)
	if err == nil && materialization.interruption != nil {
		return nil, nil, materialization.interruption
	}
	return plan, resolved, err
}

// inspectionSource borrows only this capture's constructor-owned immutable
// bytes. No parser or public plan retains those byte slices: workflow decoding
// makes new controls, skill projections expose detached manifests, and public
// Record/ReadFile remain owning exports. No verification result is retained.
func (c *NativePlanCapture) inspectionSource(ctx context.Context) (*AssetBundle, map[string][]byte, error) {
	if c.bundle == nil {
		// A zero/unconstructed public capture keeps the original refusal path.
		inputs := make([]AssetInput, len(c.sources))
		for i, source := range c.sources {
			inputs[i] = source.Input
		}
		bundle, files, _, err := describeAssetSource(ctx, inputs)
		return bundle, files, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	files := make(map[string][]byte, len(c.files))
	for _, source := range c.sources {
		// Preserve the original per-source cancellation observation, including
		// reentrant contexts. This is input reuse, never a fresh time allowance.
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !source.Input.Mode.IsDir() {
			files[source.Input.Path] = c.files[source.Input.Path]
		}
	}
	return c.SourceManifest(), files, nil
}

// ReadFile returns only an explicitly captured regular file, detached from the
// retained bytes. Absolute references and host fallback are never permitted.
func (c *NativePlanCapture) ReadFile(ref string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	data, ok := c.files[ref]
	return append([]byte(nil), data...), ok
}

// loadCaptured reads the owned capture selected by the fresh Run/Prepare gate.
// Pure projection supplies structural callbacks; actual bound execution supplies
// the configured runner's admission methods, retaining runtime prerequisites.
func (e *Executor) loadCaptured(ctx context.Context, capture *NativePlanCapture, ref string, task func(*AgentDefinition) (*AgentDefinition, error), output func(*AgentOutputContract) error) (map[string]*Workflow, error) {
	if capture == nil {
		return nil, fmt.Errorf("invalid_capture_record")
	}
	validation := newNativePlanValidation(ctx)
	materialization := newNativePlanMaterialization(ctx)
	materialization.validation = validation
	all, err := loadWorkflowClosure(ref, func(ref string) (ResolvedRef, error) {
		if err := ctx.Err(); err != nil {
			return ResolvedRef{}, err
		}
		canonical, err := CanonicalLocalRef(ref)
		return ResolvedRef{Canonical: canonical}, err
	}, func(resolved ResolvedRef) (*Workflow, error) {
		data, ok := capture.ReadFile(resolved.Canonical)
		if !ok {
			return nil, fmt.Errorf("missing_workflow")
		}
		w, err := Parse(data)
		if err != nil {
			return nil, err
		}
		if err = validateWorkflow(w, validation.schemas, validation.step, validation.protocol, validation.references, nativePlanKeys(w.Jobs)); err != nil {
			return nil, err
		}
		// Bound every retained output expansion before shared admission or the
		// ordinary lifecycle expander can normalize/copy named mutable data.
		for _, id := range nativePlanKeys(w.Jobs) {
			for _, step := range lifecycleSteps(w.Jobs[id].Steps) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				weight, reason := materialization.outputWeight(w, step.With["output"])
				if reason != "" {
					return nil, materialization.failure(reason)
				}
				materialization.outputRemaining -= weight
			}
		}
		err = admitAgentDefinitionsFrom(w, func(name string) (*AgentDefinition, error) {
			definition, reason := nativePlanDefinition(capture.files, resolved.Canonical, name, materialization)
			if reason != "" {
				return nil, materialization.failure(reason)
			}
			return definition, nil
		}, task, output)
		if err != nil {
			return nil, err
		}
		for id, job := range w.Jobs {
			if err := expandLifecycleOutputs(w, job.Steps); err != nil {
				return nil, err
			}
			w.Jobs[id] = job
		}
		return w, nil
	}, nativePlanKeys[Job], nil)
	if err != nil {
		return nil, err
	}
	if err = e.validateLoadedAgents(all); err != nil {
		return nil, err
	}
	return all, nil
}

// SourceManifest returns a detached nonsecret asset manifest without parsing a
// workflow, probing the host or creating controller/workspace state.
func (c *NativePlanCapture) SourceManifest() *AssetBundle {
	if c == nil {
		return nil
	}
	copy := *c.bundle
	copy.Entries = append([]AssetEntry(nil), c.bundle.Entries...)
	return &copy
}

func nativePlanCaptureError(err error) error {
	if contextfailure.InterruptionOnly(err) {
		return err
	}
	return fmt.Errorf("invalid_sources")
}
