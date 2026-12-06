package workflows

import (
	"context"
	"encoding/json"
	"fmt"
)

const maxHelperOriginalRootBytes = 256 << 10

// HelperOriginalRootSourceEvidence describes only the admitted original root.
// It grants neither a path lookup capability nor execution authority.
type HelperOriginalRootSourceEvidence struct {
	Version            int                      `json:"version"`
	Kind               string                   `json:"kind"`
	ExecutionAuthority string                   `json:"execution_authority"`
	CurrentRun         *HelperCurrentRun        `json:"current_run"`
	CaptureIdentity    string                   `json:"capture_identity"`
	Root               HelperOriginalRootSource `json:"root"`
}

type HelperOriginalRootSource struct {
	Workflow string `json:"workflow"`
	Mode     uint32 `json:"mode"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Data     []byte `json:"data"`
}

func decodeHelperOriginalRootSource(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_original_root_source_v1" {
		return fmt.Errorf("original root source accepts only operation")
	}
	return nil
}

func (s *taskStateService) readHelperOriginalRootSource(ctx context.Context, invocation *helperInvocation) (*HelperOriginalRootSourceEvidence, error) {
	current, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if s.executor == nil {
		return nil, fmt.Errorf("original root source executor unavailable")
	}
	view := &verifiedNativePlanRead{id: current.OriginalAction.RunID}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	if view.run == nil || view.run.ID != view.id || view.run.OriginID != current.RootRunID || view.run.NativePlanSHA != current.NativePlanIdentity || bound == nil || bound.ExpectedIdentity != current.NativePlanIdentity {
		return nil, fmt.Errorf("original root source verified binding differs")
	}
	if err = s.executor.checkCapturedNativePlanEnvelope(bound.Capture); err != nil {
		return nil, err
	}
	out, err := helperOriginalRootSource(ctx, current, bound)
	if err != nil {
		return nil, err
	}
	// Reading immutable bytes is not a lease on current ownership. Repeat the
	// full current helper admission and active owner fence before exposing them.
	after, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *after != *current {
		return nil, fmt.Errorf("original root source ownership changed")
	}
	return out, ctx.Err()
}

func helperOriginalRootSource(ctx context.Context, current *HelperCurrentRun, bound *NativePlanExecution) (*HelperOriginalRootSourceEvidence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if current == nil || bound == nil || bound.Capture == nil || bound.Entry == "" || bound.ExpectedIdentity != current.NativePlanIdentity {
		return nil, fmt.Errorf("original root source requires original admitted capture")
	}
	// Entry is engine-owned admission data, not the helper's physical workflow
	// or an input path. NativePlanCapture owns and classifies these exact bytes.
	capture := bound.Capture
	for _, source := range capture.sources {
		if source.Input.Path != bound.Entry {
			continue
		}
		input := source.Input
		if source.Classification != "nonsecret" || !input.Mode.IsRegular() || len(input.Data) == 0 || len(input.Data) > maxHelperOriginalRootBytes {
			return nil, fmt.Errorf("original root source unavailable or exceeds limit")
		}
		out := &HelperOriginalRootSourceEvidence{Version: 1, Kind: "helper-original-root-source-v1", ExecutionAuthority: "none", CurrentRun: current, CaptureIdentity: capture.Identity(), Root: HelperOriginalRootSource{Workflow: bound.Entry, Mode: uint32(input.Mode.Perm()), Size: int64(len(input.Data)), SHA256: digestBytes(input.Data), Data: append([]byte{}, input.Data...)}}
		raw, err := json.Marshal(out)
		if err != nil || len(raw) > 1<<20 {
			return nil, fmt.Errorf("original root source exceeds protocol limit")
		}
		return out, ctx.Err()
	}
	return nil, fmt.Errorf("original root source missing from original capture")
}
