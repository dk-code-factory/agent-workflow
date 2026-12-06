package plugins

import (
	"context"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type dispatcherIdentityClip struct {
	budget         *workflows.CallerDeadline
	runtimeContext context.Context
	runtimeCancel  context.CancelFunc
	stop           func() bool
	release        context.CancelFunc
}

// Only the already validated, finalized fixed capture result reaches this
// private path. Host JSON has no deadline setter or runtime-control operation.
func (b *dispatcherBridge) retainIdentityClip(ctx context.Context, result *workflows.DispatchIdentityCaptureResult) error {
	if result == nil || !result.Ready {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.identityClip == nil {
		b.identityClip = &dispatcherIdentityClip{}
	}
	clip := b.identityClip
	value := *result.CallerDeadline
	if clip.budget != nil {
		if value.BootID != clip.budget.BootID {
			return fmt.Errorf("identity capture boot binding changed")
		}
		if value.EndNS >= clip.budget.EndNS {
			return nil
		}
	}
	clip.budget = &value
	if clip.stop != nil {
		clip.stop()
		clip.stop = nil
	}
	if clip.release != nil {
		clip.release()
		clip.release = nil
	}
	if clip.runtimeContext == nil || clip.runtimeCancel == nil {
		return nil
	}
	bounded, cancel, err := workflows.WithOriginalCallerDeadline(clip.runtimeContext, &value)
	if err != nil {
		// The independent controller endpoint remains read-only observable.
		// An already-expired/rebooted dispatcher cannot continue local Python
		// work under its fresh ingress context while returning that receipt.
		clip.runtimeCancel()
		return nil
	}
	clip.release = cancel
	clip.stop = context.AfterFunc(bounded, clip.runtimeCancel)
	return nil
}

func (b *dispatcherBridge) identityClipContext(ctx context.Context, operation string) (context.Context, context.CancelFunc, error) {
	b.mu.Lock()
	var budget *workflows.CallerDeadline
	if b.identityClip != nil && b.identityClip.budget != nil {
		copy := *b.identityClip.budget
		budget = &copy
	}
	b.mu.Unlock()
	if budget == nil {
		return ctx, func() {}, nil
	}
	switch operation {
	// Fixed completed observations remain readable from a fresh observation
	// context. Pure/configured inspection and every start stay execution-bound.
	case "lookup_identity_capture", "read_identity_capture_result", "lookup_workflow", "workflow_status", "read_workflow_result", "read_workflow_gates", "lookup_session", "session_result", "read_gates", "lookup_request", "inspect_run":
		return ctx, func() {}, ctx.Err()
	}
	return workflows.WithOriginalCallerDeadline(ctx, budget)
}

func (b *dispatcherBridge) ownIdentityClipRuntime(ctx context.Context, cancel context.CancelFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.identityClip == nil {
		b.identityClip = &dispatcherIdentityClip{}
	}
	b.identityClip.runtimeContext, b.identityClip.runtimeCancel = ctx, cancel
}
func (b *dispatcherBridge) closeIdentityClip() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.identityClip == nil {
		return
	}
	if b.identityClip.stop != nil {
		b.identityClip.stop()
	}
	if b.identityClip.release != nil {
		b.identityClip.release()
	}
	b.identityClip.runtimeContext = nil
	b.identityClip.runtimeCancel = nil
	b.identityClip.stop = nil
	b.identityClip.release = nil
}
