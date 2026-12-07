package workflows

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// V2 adds only a narrowly supported, engine-to-session owner association. It
// contains no source bytes, host path, mapping selector or execution grant.
type HelperSourceMountOwnerEvidence struct {
	Version            int                    `json:"version"`
	Kind               string                 `json:"kind"`
	ExecutionAuthority string                 `json:"execution_authority"`
	CurrentRun         *HelperCurrentRun      `json:"current_run"`
	CaptureIdentity    string                 `json:"capture_identity"`
	SourceManifest     *AssetBundle           `json:"source_manifest"`
	HelperCapture      HelperSourceCapture    `json:"helper_capture"`
	SourceMount        HelperSourceMountOwner `json:"source_mount"`
}

type HelperSourceMountOwner struct {
	Version      int                                    `json:"version"`
	MountRoot    string                                 `json:"mount_root"`
	OriginRunID  string                                 `json:"origin_run_id"`
	BundleID     string                                 `json:"bundle_id"`
	Mapping      string                                 `json:"mapping"`
	OwnerMapping runtimeexec.CapturedSourceOwnerMapping `json:"owner_mapping"`
}

func decodeHelperSourceMountOwner(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_source_mount_v2" {
		return fmt.Errorf("source mount v2 accepts only operation")
	}
	return nil
}

// Resolve only the actual authenticated physical step, never a wire selector.
func (v *helperSourceObservation) ownerMappingImplementation() (*ContainerImplementation, error) {
	w := v.snapshot.Definitions[v.current.OriginalAction.Workflow]
	if w == nil {
		return nil, nativePlanInvalid()
	}
	job, ok := w.Jobs[v.current.OriginalAction.JobID]
	if !ok || !jobSourceIterationFits(job, v.current.OriginalAction.Iteration) {
		return nil, nativePlanInvalid()
	}
	var result *ContainerImplementation
	matches := 0
	for _, step := range containerContractSteps(job.Steps) {
		if step.ID != v.current.OriginalAction.StepID {
			continue
		}
		matches++
		result = step.ContainerImplementation
		if !isDockerStep(step) && job.Container != nil {
			result = job.Container.Implementation
		}
		if step.Protocol != ContainerActionV1 {
			return nil, nativePlanInvalid()
		}
	}
	if matches != 1 || result == nil {
		return nil, nativePlanInvalid()
	}
	return result, nil
}

func (s *taskStateService) readHelperSourceMountOwner(ctx context.Context, c *taskStateCapability) (*HelperSourceMountOwnerEvidence, error) {
	association := c.source
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || association == nil || c.invocation == nil || *c.invocation != association.invocation || f != association.owner {
		return nil, fmt.Errorf("source mount v2 requires actual capability launch association")
	}
	if err := association.session.CheckCapturedSource(ctx, association.pin.handle); err != nil {
		return nil, err
	}
	v, err := s.observeHelperSource(ctx, c.invocation)
	if err != nil {
		return nil, err
	}
	if !sameSourcePin(v.launch.pin, association.pin) {
		return nil, fmt.Errorf("source mount v2 original binding changed")
	}
	implementation, err := v.ownerMappingImplementation()
	if err != nil {
		return nil, err
	}
	mapping, err := association.session.ReadCapturedSourceOwnerMapping(ctx, association.pin.handle, implementation.Policy, implementation.Selection)
	if err != nil {
		return nil, err
	}
	base, err := v.metadata(ctx)
	if err != nil {
		return nil, err
	}
	if err = s.store.VerifyHelperBundle(base.HelperCapture.Bundle); err != nil {
		return nil, err
	}
	out := &HelperSourceMountOwnerEvidence{Version: 2, Kind: "helper-source-mount-v2", ExecutionAuthority: "none", CurrentRun: base.CurrentRun, CaptureIdentity: base.CaptureIdentity, SourceManifest: base.SourceManifest, HelperCapture: base.HelperCapture, SourceMount: HelperSourceMountOwner{Version: 2, MountRoot: base.SourceMount.MountRoot, OriginRunID: base.SourceMount.OriginRunID, BundleID: base.SourceMount.BundleID, Mapping: base.SourceMount.Mapping, OwnerMapping: mapping}}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > 1<<20 {
		return nil, fmt.Errorf("source mount v2 exceeds protocol limit")
	}
	// Fresh final full family/source/installed/current proof and exact owner SQL
	// fence are independent of activation; a numeric mapping never replaces them.
	after, err := s.observeHelperSource(ctx, c.invocation)
	if err != nil {
		return nil, err
	}
	if *after.current != *v.current || !sameSourcePin(after.launch.pin, association.pin) {
		return nil, fmt.Errorf("source mount v2 changed during observation")
	}
	finalImplementation, err := after.ownerMappingImplementation()
	if err != nil {
		return nil, err
	}
	finalMapping, err := association.session.ReadCapturedSourceOwnerMapping(ctx, association.pin.handle, finalImplementation.Policy, finalImplementation.Selection)
	if err != nil || finalMapping != mapping {
		return nil, fmt.Errorf("source mount v2 owner mapping changed: %v", err)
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
