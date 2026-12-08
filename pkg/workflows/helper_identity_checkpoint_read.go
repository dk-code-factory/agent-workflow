package workflows

import (
	"context"
	"errors"
	"fmt"
)

// These two original helper reads may race a legitimate checkpoint publication.
// Discard the whole observation and repeat every proof only for the typed
// checkpoint-only or validated new-child error, under this same already-bounded
// capability/request ctx. The prior view is never returned or reused.
// Prior physical ownership/membership, source and native lifecycle errors stay hard.
func (s *taskStateService) readHelperIdentityCheckpoint(ctx context.Context, invocation *helperInvocation, operation string) (any, error) {
	_, bounded := ctx.Deadline()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var value any
		var err error
		switch operation {
		case "get_current_run":
			value, err = s.store.currentHelperRun(ctx, invocation)
		case "get_current_prior_finalizer_v1":
			value, err = s.readHelperPriorFinalizer(ctx, invocation)
		default:
			return nil, fmt.Errorf("unsupported original helper identity read")
		}
		if canceled := ctx.Err(); canceled != nil {
			return nil, canceled
		}
		if err == nil {
			return value, nil
		}
		if !bounded || !(errors.Is(err, errHelperObservationAdvanced) || errors.Is(err, errHelperFamilyExtended)) {
			return nil, err
		}
	}
}
