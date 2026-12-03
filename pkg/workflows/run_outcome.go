package workflows

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

// runOutcome keeps the four published outcome fields together. Arbitration is
// pure; execution, cleanup, clocks and durable control reads belong to callers.
type runOutcome struct {
	status       string
	err          error
	failureClass string
	finishedAt   time.Time
}

func newRunOutcome(status string, err error) runOutcome {
	return runOutcome{status: status, err: err, failureClass: classifyFailure(err)}
}

func (o runOutcome) apply(run *Run) {
	run.Status, run.FailureClass, run.FinishedAt = o.status, o.failureClass, o.finishedAt
	run.Error = ""
	if o.err != nil {
		run.Error = o.err.Error()
	}
}

func attentionRunOutcome(o runOutcome, err error) runOutcome {
	if err == nil {
		return o
	}
	return newRunOutcome(RunStatusNeedsAttention, errors.Join(o.err, err))
}

// cancelRunOutcome preserves independent failures on explicit cancellation.
// A deadline retains canceled status; classification still considers all causes.
func cancelRunOutcome(o runOutcome, err error) runOutcome {
	if err == nil {
		return o
	}
	joined := errors.Join(o.err, err)
	status := RunStatusCanceled
	if err == context.Canceled && !cancellationOnly(joined) {
		status = RunStatusFailed
	}
	return newRunOutcome(status, joined)
}

// jobRunOutcome is ordinary completion policy, before supervised cleanup.
// Continued failures contribute no run error; ordered non-iteration jobs retain
// their stronger failure contract. Recovery does not use this aggregation.
func jobRunOutcome(jobs map[string]Job, results map[string]JobExecution, order []string, ordered bool, cancelErr, storeErr error) runOutcome {
	var runErr error
	needsAttention := false
	waiting := false
	for _, id := range order {
		job := results[id]
		if job.Status == RunStatusWaiting || job.Status == RunStatusInterrupted {
			waiting = true
		}
		if job.Status == RunStatusNeedsAttention {
			needsAttention = true
		}
		if (job.Status == RunStatusFailed && (!jobs[id].ContinueOnError || (ordered && jobs[id].ForEach == nil))) || job.Status == RunStatusNeedsAttention {
			jobErr := fmt.Errorf("job %s: %s", id, job.Error)
			unsafeClass := retainedJobUnsafeClass(job)
			workerUnsafeClass := retainedJobWorkerUnsafeClass(job)
			identities := retainedJobFailureIdentities(job)
			if job.FailureClass == "schema" || hardFailureClass(job.FailureClass) || unsafeClass != "" || workerUnsafeClass != "" || len(identities) != 0 {
				jobErr = lifecycleError(StepExecution{Status: job.Status, Error: jobErr.Error(), FailureClass: job.FailureClass, UnsafeFailureClass: unsafeClass, WorkerUnsafeFailureClass: workerUnsafeClass, FailureIdentities: identities})
			}
			if job.FailureClass == "provider_failure" {
				jobErr = fmt.Errorf("%w: %w", ErrProviderFailure, jobErr)
			}
			if job.FailureClass == "usage_exhausted" {
				jobErr = fmt.Errorf("%w: %w", ErrUsageExhausted, jobErr)
			}
			// Structural iteration controllers retain cancellation as a hard
			// checkpoint guard. Preserve its cause through enclosing reusable
			// workflows so a clean sibling cancellation cannot override an input
			// suspension; independent cleanup failures keep their own class.
			if job.FailureClass == "canceled" && cancelErr == context.Canceled {
				jobErr = fmt.Errorf("job %s: %w", id, context.Canceled)
			}
			if ordered && job.FailureClass != "provider_failure" && job.FailureClass != "usage_exhausted" && !cancellationOnly(jobErr) {
				jobErr = fmt.Errorf("%w: %w", errIterationBlocked, jobErr)
			}
			if job.FailureClass == "action_integrity" {
				jobErr = fmt.Errorf("%w: %w", ErrActionIntegrity, jobErr)
			}
			runErr = errors.Join(runErr, jobErr)
		}
	}
	status := RunStatusSucceeded
	if waiting {
		status = RunStatusWaiting
	}
	if runErr != nil {
		status = RunStatusFailed
	}
	outcome := cancelRunOutcome(newRunOutcome(status, runErr), cancelErr)
	if needsAttention || errors.Is(outcome.err, process.ErrCleanup) {
		outcome = newRunOutcome(RunStatusNeedsAttention, outcome.err)
	}
	if storeErr != nil {
		outcome = newRunOutcome(RunStatusFailed, errors.Join(outcome.err, iterationPersistence(storeErr, ordered)))
	}
	return outcome
}

type runFinalization struct {
	cleanupErr error
	cancelErr  error
	usageErr   error
	controlErr error
	control    ExternalInputControl
}

// finalizedRunOutcome runs only after supervised cleanup and evidence collection.
// Precedence: cleanup uncertainty, late cancellation, usage/control-read failure,
// then durable Cancel or a pause supported solely by cancellation evidence.
func finalizedRunOutcome(outcome runOutcome, final runFinalization, now time.Time) runOutcome {
	outcome = attentionRunOutcome(outcome, final.cleanupErr)
	if outcome.status != RunStatusNeedsAttention {
		outcome = cancelRunOutcome(outcome, final.cancelErr)
	}
	outcome = attentionRunOutcome(outcome, final.usageErr)
	outcome = attentionRunOutcome(outcome, final.controlErr)
	if final.controlErr == nil && outcome.status != RunStatusNeedsAttention {
		if final.control.Canceled {
			outcome.status = RunStatusCanceled
		} else if final.control.Paused && (outcome.err == nil || cancellationOnly(outcome.err)) {
			outcome = newRunOutcome(RunStatusInterrupted, nil)
		}
	}
	outcome.finishedAt = now
	if outcome.status == RunStatusWaiting || outcome.status == RunStatusInterrupted {
		outcome.finishedAt = time.Time{}
	}
	return outcome
}

// publicationRunOutcome uses persisted classification rather than reconstructing
// error identities from diagnostic text. Its controls must be read in the same
// transaction as publication; child runs honor root Cancel but not root pause.
func publicationRunOutcome(run Run, control ExternalInputControl, root bool, now time.Time) runOutcome {
	outcome := runOutcome{status: run.Status, failureClass: run.FailureClass, finishedAt: run.FinishedAt}
	if run.Error != "" {
		outcome.err = errors.New(run.Error)
	}
	switch outcome.status {
	case RunStatusRunning, RunStatusQueued, RunStatusNeedsAttention:
		return outcome
	}
	if control.Canceled {
		outcome.status, outcome.finishedAt = RunStatusCanceled, now
	} else if root && control.Paused && (outcome.failureClass == "" || outcome.failureClass == "canceled") {
		outcome = newRunOutcome(RunStatusInterrupted, nil)
	}
	return outcome
}
