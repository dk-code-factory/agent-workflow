package contextfailure

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestInterruptionOnlyChecksEveryCause(t *testing.T) {
	independent := errors.New("evidence drift")
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false}, {"cancel", context.Canceled, true}, {"deadline", context.DeadlineExceeded, true},
		{"wrapped deadline", fmt.Errorf("read: %w", context.DeadlineExceeded), true},
		{"mixed interrupts", errors.Join(context.Canceled, fmt.Errorf("read: %w", context.DeadlineExceeded)), true},
		{"independent", independent, false}, {"cancel and independent", errors.Join(context.Canceled, independent), false},
		{"nested independent", fmt.Errorf("read: %w", errors.Join(context.DeadlineExceeded, independent)), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := InterruptionOnly(test.err); got != test.want {
				t.Fatalf("InterruptionOnly(%v)=%v, want %v", test.err, got, test.want)
			}
		})
	}
}
