package workflows

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestHelperCheckpointReadPriorOriginalTypedFailureIsNotAuthority(t *testing.T) {
	checkpointReadFixture(t, "get_current_prior_finalizer_v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		v := installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
			if n == 1 {
				return checkpointReadSave(ctx, s, ac.RunID, n)
			}
			return nil
		})
		got, err := s.readHelperPriorFinalizer(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
		if got != nil || !errors.Is(err, errHelperObservationAdvanced) || v.seen[v.first] != 1 {
			return fmt.Errorf("original prior method must refuse typed changed cut: value=%v err=%v proofs=%v", got, err, v.seen)
		}
		return nil
	})
}
