package workflows

import (
	"context"
	"fmt"
	"math"
	"time"
)

// OriginalContextDeadlineV1 carries an existing physical caller end to a helper.
// It introduces no timeout, retention authority or change to cancellation.
const OriginalContextDeadlineV1 = "original-context-v1"

// HelperCallerDeadline is ephemeral stdin control for this exact hook. The clock
// is shared with the installed dispatcher carrier; the scope is a helper action,
// never a dispatcher source selection or a retained lease.
type HelperCallerDeadline struct {
	Version int                       `json:"version"`
	Clock   string                    `json:"clock"`
	EndNS   int64                     `json:"end_ns"`
	Scope   HelperCallerDeadlineScope `json:"scope"`
}
type HelperCallerDeadlineScope struct {
	Phase        string             `json:"phase"`
	Context      ActionContext      `json:"context"`
	RuntimeOwner HelperRuntimeOwner `json:"runtime_owner"`
}

func helperDeadlineTuple(end int64, f executionFence, ac ActionContext, phase string) *HelperCallerDeadline {
	ac.ExecutionFingerprint, ac.CredentialRefs = "", ""
	return &HelperCallerDeadline{Version: 1, Clock: "linux-clock-monotonic-v1", EndNS: end, Scope: HelperCallerDeadlineScope{Phase: phase, Context: ac, RuntimeOwner: HelperRuntimeOwner{RunID: f.id, Generation: f.generation}}}
}

func helperDeadline(ctx context.Context, declaration string, ac ActionContext, phase string) (*HelperCallerDeadline, error) {
	if declaration == "" {
		return nil, nil
	}
	if declaration != OriginalContextDeadlineV1 {
		return nil, fmt.Errorf("unsupported helper caller deadline")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, fmt.Errorf("helper caller deadline requires original context deadline")
	}
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok {
		return nil, fmt.Errorf("helper caller deadline requires execution ownership")
	}
	// Sample the raw clock first, then the Go remainder. Sampling can shorten the
	// transmitted end, and never grants elapsed construction time back to a helper.
	tick, err := helperMonotonicNS()
	if err != nil {
		return nil, err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	if tick <= 0 || int64(remaining) > math.MaxInt64-tick {
		return nil, fmt.Errorf("helper caller deadline exceeds monotonic bounds")
	}
	return helperDeadlineTuple(tick+int64(remaining), f, ac, phase), nil
}
