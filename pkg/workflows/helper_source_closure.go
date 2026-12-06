package workflows

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"sort"
)

// HelperSourceClosureEvidence reads the original nonsecret source closure.
// The helper's retained mount supplies alias bytes; Sources supplies the exact
// complement. Neither this evidence nor its inventory authorizes execution.
type HelperSourceClosureEvidence struct {
	Version            int                      `json:"version"`
	Kind               string                   `json:"kind"`
	ExecutionAuthority string                   `json:"execution_authority"`
	CurrentRun         *HelperCurrentRun        `json:"current_run"`
	CaptureIdentity    string                   `json:"capture_identity"`
	SourceManifest     *AssetBundle             `json:"source_manifest"`
	HelperCapture      HelperSourceCapture      `json:"helper_capture"`
	Sources            []HelperSourceComplement `json:"sources"`
}

type HelperSourceCapture struct {
	Workflow string              `json:"workflow"`
	Bundle   *HelperBundle       `json:"bundle"`
	Aliases  []HelperSourceAlias `json:"aliases"`
}

type HelperSourceAlias struct {
	SourcePath string `json:"source_path"`
	MountPath  string `json:"mount_path"`
}

type HelperSourceComplement struct {
	Path string `json:"path"`
	Data []byte `json:"data"`
}

func decodeHelperSourceClosure(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_source_closure_v1" {
		return fmt.Errorf("source closure accepts only operation")
	}
	return nil
}

func (s *taskStateService) readHelperSourceClosure(ctx context.Context, invocation *helperInvocation) (*HelperSourceClosureEvidence, error) {
	if s.executor == nil {
		return nil, fmt.Errorf("source closure executor unavailable")
	}
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || f.owner == "" || invocation == nil {
		return nil, fmt.Errorf("source closure requires execution ownership")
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
	if view.run == nil || view.run.ID != view.id || view.run.OriginID != current.RootRunID || view.run.NativePlanSHA != current.NativePlanIdentity || bound == nil || bound.ExpectedIdentity != current.NativePlanIdentity {
		return nil, fmt.Errorf("source closure verified original binding differs")
	}
	if err = s.executor.checkCapturedNativePlanEnvelope(bound.Capture); err != nil {
		return nil, err
	}
	out, err := helperSourceClosure(ctx, current, bound.Capture, view.snapshot)
	if err != nil {
		return nil, err
	}
	if err = s.store.VerifyHelperBundle(out.HelperCapture.Bundle); err != nil {
		return nil, err
	}
	// Materialization is not a lease. Restore admission and active ownership
	// once more after reading the original capture and owned helper bundle.
	after, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *after != *current {
		return nil, fmt.Errorf("source closure ownership changed")
	}
	return out, nil
}

func helperSourceClosureMetadata(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture, snap Snapshot) (*HelperSourceClosureEvidence, error) {
	fail := func() (*HelperSourceClosureEvidence, error) {
		return nil, fmt.Errorf("source closure requires one captured structured helper bundle")
	}
	if current == nil || capture == nil {
		return fail()
	}
	ref := current.OriginalAction.Workflow
	raw, ok := capture.ReadFile(ref)
	if !ok {
		return fail()
	}
	w, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	job, ok := w.Jobs[current.OriginalAction.JobID]
	if !ok || job.Uses != "" || job.ForEach != nil || snap.Definitions[ref] == nil {
		return fail()
	}
	retainedJob, ok := snap.Definitions[ref].Jobs[current.OriginalAction.JobID]
	if !ok {
		return fail()
	}
	var declarations []string
	var bundle *HelperBundle
	matched := false
	for i, step := range job.Steps {
		if stepID(step, i) != current.OriginalAction.StepID {
			continue
		}
		if matched || step.Protocol != ContainerActionV1 || i >= len(retainedJob.Steps) {
			return fail()
		}
		matched = true
		p := retainedJob.Steps[i].ContainerImplementation
		declarations = step.Files
		if !isDockerStep(step) {
			if job.Container == nil || retainedJob.Container == nil {
				return fail()
			}
			declarations = job.Container.Files
			p = retainedJob.Container.Implementation
		}
		if p == nil || p.Bundle == nil || p.Bundle.OriginID != current.RootRunID {
			return fail()
		}
		bundle = p.Bundle
	}
	if !matched || len(declarations) == 0 {
		return fail()
	}
	return helperSourceMetadataFromBundle(current, capture, ref, declarations, bundle)
}

// Both finite source projections use the same original bundle/alias geometry.
// This private builder establishes no authority and never selects a workflow.
func helperSourceMetadataFromBundle(current *HelperCurrentRun, capture *NativePlanCapture, ref string, declarations []string, bundle *HelperBundle) (*HelperSourceClosureEvidence, error) {
	fail := func() (*HelperSourceClosureEvidence, error) {
		return nil, fmt.Errorf("source closure requires one captured structured helper bundle")
	}
	files, err := capture.capturedHelperFiles(ref, declarations)
	if err != nil {
		return nil, err
	}
	actual := append([]HelperFile(nil), bundle.Files...)
	sort.Slice(actual, func(i, j int) bool { return actual[i].Path < actual[j].Path })
	if len(files) == 0 || bundle.ID != actionHash(files) || !reflect.DeepEqual(files, actual) {
		return fail()
	}
	ownedBundle := &HelperBundle{OriginID: bundle.OriginID, ID: bundle.ID, Files: actual}
	out := &HelperSourceClosureEvidence{Version: 1, Kind: "helper-source-closure-v1", ExecutionAuthority: "none", CurrentRun: current, CaptureIdentity: capture.Identity(), SourceManifest: capture.SourceManifest(), HelperCapture: HelperSourceCapture{Workflow: ref, Bundle: ownedBundle, Aliases: []HelperSourceAlias{}}, Sources: []HelperSourceComplement{}}
	for _, file := range files {
		source := path.Join(path.Dir(ref), file.Path)
		if _, ok := capture.files[source]; !ok {
			return fail()
		}
		out.HelperCapture.Aliases = append(out.HelperCapture.Aliases, HelperSourceAlias{SourcePath: source, MountPath: file.Path})
	}
	return out, nil
}

func helperSourceClosure(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture, snap Snapshot) (*HelperSourceClosureEvidence, error) {
	out, err := helperSourceClosureMetadata(ctx, current, capture, snap)
	if err != nil {
		return nil, err
	}
	fail := func() (*HelperSourceClosureEvidence, error) {
		return nil, fmt.Errorf("source closure requires one captured structured helper bundle")
	}
	mounted := make(map[string]bool, len(out.HelperCapture.Aliases))
	for _, alias := range out.HelperCapture.Aliases {
		mounted[alias.SourcePath] = true
	}
	// Account for base64 expansion and per-file JSON before copying any source
	// bytes. Keep the existing one-megabyte task-state response ceiling; an
	// oversized closure is refused as a whole, never truncated or paginated.
	base, err := json.Marshal(out)
	if err != nil || len(base) > 1<<20 {
		return nil, fmt.Errorf("source closure exceeds protocol limit")
	}
	size := len(base)
	for _, entry := range out.SourceManifest.Entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.Kind != "file" || mounted[entry.Path] {
			continue
		}
		data, ok := capture.files[entry.Path]
		if !ok {
			return fail()
		}
		header, _ := json.Marshal(HelperSourceComplement{Path: entry.Path})
		size += len(header) + base64.StdEncoding.EncodedLen(len(data)) + 3
		if size > 1<<20 {
			return nil, fmt.Errorf("source closure exceeds protocol limit")
		}
		out.Sources = append(out.Sources, HelperSourceComplement{Path: entry.Path, Data: append([]byte{}, data...)})
	}
	return out, nil
}
