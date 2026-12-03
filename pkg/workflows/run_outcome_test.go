package workflows

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

func TestJobRunOutcomePrecedence(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		jobStatus                              string
		jobClass                               string
		continued, ordered, iteration, waiting bool
		cancelErr, storeErr                    error
		status, class                          string
		errorContains                          error
	}{
		{name: "success", jobStatus: RunStatusSucceeded, status: RunStatusSucceeded},
		{name: "failure", jobStatus: RunStatusFailed, status: RunStatusFailed, class: "execution"},
		{name: "continued", jobStatus: RunStatusFailed, continued: true, status: RunStatusSucceeded},
		{name: "ordered-continued", jobStatus: RunStatusFailed, continued: true, ordered: true, status: RunStatusFailed, class: "iteration_blocked", errorContains: errIterationBlocked},
		{name: "iteration-continued", jobStatus: RunStatusFailed, continued: true, ordered: true, iteration: true, status: RunStatusSucceeded},
		{name: "provider", jobStatus: RunStatusFailed, jobClass: "provider_failure", ordered: true, status: RunStatusFailed, class: "provider_failure", errorContains: ErrProviderFailure},
		{name: "usage", jobStatus: RunStatusFailed, jobClass: "usage_exhausted", ordered: true, status: RunStatusFailed, class: "usage_exhausted", errorContains: ErrUsageExhausted},
		{name: "integrity", jobStatus: RunStatusNeedsAttention, jobClass: "action_integrity", status: RunStatusNeedsAttention, class: "action_integrity", errorContains: ErrActionIntegrity},
		{name: "waiting", jobStatus: RunStatusSucceeded, waiting: true, status: RunStatusWaiting},
		{name: "failure-over-waiting", jobStatus: RunStatusFailed, waiting: true, status: RunStatusFailed, class: "execution"},
		{name: "cancel", jobStatus: RunStatusSucceeded, cancelErr: context.Canceled, status: RunStatusCanceled, class: "canceled", errorContains: context.Canceled},
		{name: "failure-and-cancel", jobStatus: RunStatusFailed, cancelErr: context.Canceled, status: RunStatusFailed, class: "execution", errorContains: context.Canceled},
		{name: "nested-cancel-and-wait", jobStatus: RunStatusFailed, jobClass: "canceled", cancelErr: context.Canceled, waiting: true, status: RunStatusCanceled, class: "canceled", errorContains: context.Canceled},
		{name: "timeout-and-failure", jobStatus: RunStatusFailed, cancelErr: context.DeadlineExceeded, status: RunStatusCanceled, class: "timeout", errorContains: context.DeadlineExceeded},
		{name: "attention-over-cancel", jobStatus: RunStatusNeedsAttention, cancelErr: context.Canceled, status: RunStatusNeedsAttention, class: "execution", errorContains: context.Canceled},
		{name: "checkpoint-over-attention", jobStatus: RunStatusNeedsAttention, storeErr: errStepPersistence, status: RunStatusFailed, class: "storage", errorContains: errStepPersistence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := Job{ContinueOnError: tc.continued}
			if tc.iteration {
				job.ForEach = &ForEach{}
			}
			jobs := map[string]Job{"work": job}
			results := map[string]JobExecution{"work": {Status: tc.jobStatus, FailureClass: tc.jobClass, Error: "independent failure"}}
			order := []string{"work"}
			if tc.waiting {
				jobs["gate"] = Job{}
				results["gate"] = JobExecution{Status: RunStatusWaiting}
				order = append(order, "gate")
			}
			outcome := jobRunOutcome(jobs, results, order, tc.ordered, tc.cancelErr, tc.storeErr)
			assertRunOutcome(t, outcome, tc.status, tc.class, time.Time{})
			if tc.errorContains != nil && !errors.Is(outcome.err, tc.errorContains) {
				t.Fatalf("lost cause %v: %v", tc.errorContains, outcome.err)
			}
		})
	}
}

func TestFinalizedRunOutcomePrecedence(t *testing.T) {
	now := time.Date(2026, 12, 3, 1, 2, 3, 0, time.UTC)
	independent := errors.New("independent failure")
	usageErr := errors.New("usage unavailable")
	for _, tc := range []struct {
		name, initial string
		initialErr    error
		final         runFinalization
		status, class string
		unfinished    bool
		cause         error
	}{
		{name: "success", initial: RunStatusSucceeded, status: RunStatusSucceeded},
		{name: "waiting", initial: RunStatusWaiting, status: RunStatusWaiting, unfinished: true},
		{name: "late-cancel", initial: RunStatusSucceeded, final: runFinalization{cancelErr: context.Canceled}, status: RunStatusCanceled, class: "canceled", cause: context.Canceled},
		{name: "independent-failure-and-cancel", initial: RunStatusFailed, initialErr: independent, final: runFinalization{cancelErr: context.Canceled}, status: RunStatusFailed, class: "execution", cause: independent},
		{name: "timeout", initial: RunStatusFailed, initialErr: independent, final: runFinalization{cancelErr: context.DeadlineExceeded}, status: RunStatusCanceled, class: "timeout", cause: independent},
		{name: "cleanup-over-cancel", initial: RunStatusSucceeded, final: runFinalization{cleanupErr: process.ErrCleanup, cancelErr: context.Canceled, control: ExternalInputControl{Canceled: true, Paused: true}}, status: RunStatusNeedsAttention, class: "needs_attention", cause: process.ErrCleanup},
		{name: "attention-over-late-cancel", initial: RunStatusNeedsAttention, initialErr: independent, final: runFinalization{cancelErr: context.Canceled}, status: RunStatusNeedsAttention, class: "execution", cause: independent},
		{name: "usage-over-cancel", initial: RunStatusSucceeded, final: runFinalization{cancelErr: context.Canceled, usageErr: usageErr}, status: RunStatusNeedsAttention, class: "execution", cause: usageErr},
		{name: "control-read-over-pause", initial: RunStatusSucceeded, final: runFinalization{controlErr: errStepPersistence, control: ExternalInputControl{Paused: true}}, status: RunStatusNeedsAttention, class: "storage", cause: errStepPersistence},
		{name: "pause", initial: RunStatusSucceeded, final: runFinalization{control: ExternalInputControl{Paused: true}}, status: RunStatusInterrupted, unfinished: true},
		{name: "pause-clears-cancel", initial: RunStatusCanceled, initialErr: context.Canceled, final: runFinalization{control: ExternalInputControl{Paused: true}}, status: RunStatusInterrupted, unfinished: true},
		{name: "failure-over-pause", initial: RunStatusFailed, initialErr: independent, final: runFinalization{control: ExternalInputControl{Paused: true}}, status: RunStatusFailed, class: "execution", cause: independent},
		{name: "durable-cancel-over-pause-and-failure", initial: RunStatusFailed, initialErr: independent, final: runFinalization{control: ExternalInputControl{Canceled: true, Paused: true}}, status: RunStatusCanceled, class: "execution", cause: independent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome := finalizedRunOutcome(newRunOutcome(tc.initial, tc.initialErr), tc.final, now)
			finished := now
			if tc.unfinished {
				finished = time.Time{}
			}
			assertRunOutcome(t, outcome, tc.status, tc.class, finished)
			if tc.cause != nil && !errors.Is(outcome.err, tc.cause) {
				t.Fatalf("lost cause %v: %v", tc.cause, outcome.err)
			}
			if tc.status == RunStatusInterrupted && outcome.err != nil {
				t.Fatalf("interruption retained error: %v", outcome.err)
			}
		})
	}
}

func TestPublicationRunOutcomePrecedence(t *testing.T) {
	earlier := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	now := earlier.Add(time.Hour)
	for _, tc := range []struct {
		name, initial, class string
		control              ExternalInputControl
		child                bool
		status               string
		clear                bool
		finished             time.Time
	}{
		{name: "completed", initial: RunStatusSucceeded, status: RunStatusSucceeded, finished: earlier},
		{name: "late-cancel", initial: RunStatusSucceeded, control: ExternalInputControl{Canceled: true}, status: RunStatusCanceled, finished: now},
		{name: "cancel-over-failure", initial: RunStatusFailed, class: "command", control: ExternalInputControl{Canceled: true, Paused: true}, status: RunStatusCanceled, finished: now},
		{name: "cancel-child", initial: RunStatusWaiting, control: ExternalInputControl{Canceled: true}, child: true, status: RunStatusCanceled, finished: now},
		{name: "pause", initial: RunStatusSucceeded, control: ExternalInputControl{Paused: true}, status: RunStatusInterrupted, clear: true},
		{name: "pause-cancel-only", initial: RunStatusCanceled, class: "canceled", control: ExternalInputControl{Paused: true}, status: RunStatusInterrupted, clear: true},
		{name: "failure-over-pause", initial: RunStatusFailed, class: "command", control: ExternalInputControl{Paused: true}, status: RunStatusFailed, finished: earlier},
		{name: "child-ignores-pause", initial: RunStatusSucceeded, control: ExternalInputControl{Paused: true}, child: true, status: RunStatusSucceeded, finished: earlier},
		{name: "attention-over-controls", initial: RunStatusNeedsAttention, class: "needs_attention", control: ExternalInputControl{Canceled: true, Paused: true}, status: RunStatusNeedsAttention, finished: earlier},
		{name: "running-not-terminal", initial: RunStatusRunning, control: ExternalInputControl{Canceled: true, Paused: true}, status: RunStatusRunning, finished: earlier},
		{name: "queued-not-terminal", initial: RunStatusQueued, control: ExternalInputControl{Canceled: true, Paused: true}, status: RunStatusQueued, finished: earlier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := Run{Status: tc.initial, Error: "retained diagnostic", FailureClass: tc.class, FinishedAt: earlier}
			outcome := publicationRunOutcome(run, tc.control, !tc.child, now)
			class := tc.class
			if tc.clear {
				class = ""
			}
			assertRunOutcome(t, outcome, tc.status, class, tc.finished)
			outcome.apply(&run)
			expected := "retained diagnostic"
			if tc.clear {
				expected = ""
			}
			if run.Error != expected {
				t.Fatalf("diagnostic=%q, want %q", run.Error, expected)
			}
		})
	}
}

func assertRunOutcome(t *testing.T, o runOutcome, status, class string, finished time.Time) {
	t.Helper()
	if o.status != status || o.failureClass != class || !o.finishedAt.Equal(finished) {
		t.Fatalf("outcome=%+v, want status=%s class=%s finished=%v", o, status, class, finished)
	}
	run := Run{Status: "stale", Error: "stale", FailureClass: "stale", FinishedAt: time.Now()}
	o.apply(&run)
	if run.Status != status || run.FailureClass != class || !run.FinishedAt.Equal(finished) {
		t.Fatalf("published fields diverged: %+v", run)
	}
	expected := ""
	if o.err != nil {
		expected = o.err.Error()
	}
	if run.Error != expected {
		t.Fatalf("diagnostic=%q, want %q", run.Error, expected)
	}
}
