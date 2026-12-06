package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Installed only by the production container registrar. Custom execution
// boundaries and generic application actions keep their recovery contract.
type containerCheckpointValidator struct {
	executor       *Executor
	step           Step
	implementation *ContainerImplementation
}

func (v *containerCheckpointValidator) validate(ctx context.Context, r ActionAttempt) error {
	// An existing shared endpoint does not perform a new metadata proof. Keep
	// the independent recovery proof on that path, including its size check.
	if ctx.Value(jobContainerKey{}) != nil {
		if err := v.executor.validateContainerRecoveryRequestWithDeadline(ctx, r.Context, r.Input, r.Bindings, r.Result, v.step.CallerDeadline != ""); err != nil {
			return err
		}
	}
	response, err := v.executor.containerHook(ctx, v.step, v.implementation, r.Context, "validate_checkpoint", r.Input, r.Bindings, r.Result)
	if err != nil {
		return err
	}
	if response.Valid == nil || !*response.Valid {
		return fmt.Errorf("helper checkpoint validation failed")
	}
	return nil
}

// Pure geometry shared by pre-admission/post-handler recovery and completed
// checkpoint validation. It never establishes source or execution authority.
func validateContainerRecoveryEnvelope(f executionFence, ac ActionContext, input, bindings json.RawMessage, result ActionValue, opted bool, group string, present bool) error {
	var reserved *taskStateDescriptor
	if present {
		reserved = &taskStateDescriptor{Socket: taskStateMount + "/rpc.sock", Token: strings.Repeat("0", 64), Group: group}
	}
	// Future validation reserves a full run ID and generation width, exactly as
	// the original admission check, even when the current owner is shorter.
	f.id = strings.Repeat("0", max(32, len(f.id)))
	f.generation = math.MaxInt64
	var deadline *HelperCallerDeadline
	if opted {
		deadline = helperDeadlineTuple(math.MaxInt64, f, ac, "validate_checkpoint")
	}
	if _, err := encodeContainerRequestWithDeadline(f, ac, "validate_checkpoint", input, bindings, result, deadline, reserved); err != nil {
		return fmt.Errorf("helper recovery request exceeds the combined input/bindings/result budget: %w", err)
	}
	return nil
}
