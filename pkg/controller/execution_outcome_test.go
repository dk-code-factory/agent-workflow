package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestFallbackExecutionOutcome(t *testing.T) {
	now := time.Date(2026, 12, 3, 1, 2, 3, 0, time.UTC)
	ordinary := errors.New("independent failure")
	for _, tc := range []struct {
		name, current string
		err           error
		canceled      bool
		status, class string
		publish       bool
	}{
		{name: "no-error", current: workflows.RunStatusRunning},
		{name: "pre-execution-failure", current: workflows.RunStatusQueued, err: ordinary, status: workflows.RunStatusNeedsAttention, class: "execution", publish: true},
		{name: "running-failure", current: workflows.RunStatusRunning, err: ordinary, status: workflows.RunStatusNeedsAttention, class: "execution", publish: true},
		{name: "unrequested-cancel", current: workflows.RunStatusRunning, err: context.Canceled, status: workflows.RunStatusNeedsAttention, class: "canceled", publish: true},
		{name: "requested-cancel", current: workflows.RunStatusRunning, err: context.Canceled, canceled: true, status: workflows.RunStatusCanceled, class: "canceled", publish: true},
		{name: "requested-mixed-cancel", current: workflows.RunStatusRunning, err: errors.Join(ordinary, context.Canceled), canceled: true, status: workflows.RunStatusCanceled, class: "execution", publish: true},
		{name: "cleanup-over-cancel", current: workflows.RunStatusRunning, err: errors.Join(process.ErrCleanup, context.Canceled), canceled: true, status: workflows.RunStatusNeedsAttention, class: "needs_attention", publish: true},
		{name: "keep-completed", current: workflows.RunStatusSucceeded, err: ordinary},
		{name: "keep-waiting", current: workflows.RunStatusWaiting, err: context.Canceled, canceled: true},
		{name: "cleanup-after-completion", current: workflows.RunStatusSucceeded, err: process.ErrCleanup, status: workflows.RunStatusNeedsAttention, class: "needs_attention", publish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := workflows.Run{Status: tc.current, Error: "old diagnostic", FailureClass: "old class"}
			outcome, publish := fallbackExecutionOutcome(current, tc.err, tc.canceled, now)
			if publish != tc.publish {
				t.Fatalf("publish=%v, want %v", publish, tc.publish)
			}
			if !publish {
				return
			}
			outcome.apply(&current)
			if current.Status != tc.status || current.FailureClass != tc.class || current.Error != tc.err.Error() || !current.FinishedAt.Equal(now) {
				t.Fatalf("outcome=%+v, want status=%s class=%s finished=%v error=%v", current, tc.status, tc.class, now, tc.err)
			}
		})
	}
}
