package controller

import (
	"context"
	"errors"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type executionOutcome struct {
	status       string
	errorText    string
	failureClass string
	finishedAt   time.Time
}

func (o executionOutcome) apply(run *workflows.Run) {
	run.Status, run.Error, run.FailureClass, run.FinishedAt = o.status, o.errorText, o.failureClass, o.finishedAt
}

// fallbackExecutionOutcome is deliberately separate from ordinary executor
// completion and recovery. The controller has only the current durable status,
// a returned failure, and an observed cancellation request after workers stop.
func fallbackExecutionOutcome(current workflows.Run, err error, canceled bool, now time.Time) (executionOutcome, bool) {
	if err == nil || (current.Status != workflows.RunStatusQueued && current.Status != workflows.RunStatusRunning && !errors.Is(err, process.ErrCleanup)) {
		return executionOutcome{}, false
	}
	status := workflows.RunStatusNeedsAttention
	if errors.Is(err, context.Canceled) && !errors.Is(err, process.ErrCleanup) && canceled {
		status = workflows.RunStatusCanceled
	}
	return executionOutcome{status: status, errorText: err.Error(), failureClass: workflows.FailureClass(err), finishedAt: now}, true
}
