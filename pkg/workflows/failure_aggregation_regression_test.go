package workflows

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOrderedParallelContinuesObservedNativeFailure(t *testing.T) {
	e, _, _ := agentTaskFixture(t, `jobs:
  task:
    steps:
      - parallel:
          - id: fail
            continue-on-error: true
            uses: agent/run
            with: {agent: reviewer.yaml, prompt: fail}
          - id: sibling
            uses: agent/run
            with: {agent: reviewer.yaml, prompt: sibling}
      - id: disposition
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: disposition}
`, func(req SessionRequest) (map[string]any, error) {
		if req.Prompt == "fail" {
			return nil, ErrProviderFailure
		}
		return map[string]any{"text": req.Prompt}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", ordered: true})
	if err != nil || run.Status != RunStatusSucceeded {
		t.Fatal(run, err)
	}
	steps := run.Jobs["task"].Steps
	if steps["fail"].Status != RunStatusFailed || steps["sibling"].Status != RunStatusSucceeded || steps["disposition"].Outputs["text"] != "disposition" {
		t.Fatal(steps)
	}
}

func TestSequentialIterationFailureSurvivesLaterInputGate(t *testing.T) {
	e, store := iterationExecutor(t, agentFunc(func(_ context.Context, req AgentRequest) (map[string]any, error) {
		if req.Prompt == "fail" {
			return nil, ErrProviderFailure
		}
		return map[string]any{"text": "ok"}, nil
	}))
	writeWorkflow(t, e.WorkspaceDir, "child.yml", `on:
  workflow_call:
    inputs:
      task: {type: string, required: true}
      ordinal: {type: number}
      identity: {type: string}
jobs:
  work:
    steps:
      - id: question
        if: inputs.task == 'gate'
        uses: input/wait
        with: {prompt: 'Continue?', evidence-id: retained}
      - id: run
        if: inputs.task != 'gate'
        uses: agent/run
        with: {prompt: '${{ inputs.task }}', agent: reviewer.yaml}
`)
	run, err := e.Run(t.Context(), iterationRequest("fail", "gate"))
	if !errors.Is(err, ErrProviderFailure) || run.Status != RunStatusFailed || run.Jobs["review"].Status != RunStatusFailed {
		t.Fatal(run, err)
	}
	job := run.Jobs["review"]
	if len(job.Items) != 2 || job.Items[0].Status != "provider_failure" || job.Items[1].Status != "waiting" {
		t.Fatal(job)
	}
	gates, err := store.Inputs(t.Context(), run.ID)
	if err != nil || len(gates) != 1 || gates[0].State != "pending" {
		t.Fatal("gate lost while retaining failure", gates, err)
	}
}

func TestDeadlineRetainsIndependentCheckpointedActionFailure(t *testing.T) {
	ctx := signaledDeadlineContext{Context: t.Context(), expired: make(chan struct{})}
	e, store := durableExecutor(t, actionSource, nil)
	var calls atomic.Int32
	spec := readSpec(&calls)
	spec.Handler = func(callCtx context.Context, _ ActionContext, _ actionInput) (ActionResult[actionOutput], error) {
		close(ctx.expired)
		select {
		case <-callCtx.Done():
		case <-time.After(5 * time.Second):
			return ActionResult[actionOutput]{}, errors.New("deadline did not propagate")
		}
		return ActionResult[actionOutput]{}, errors.Join(io.ErrUnexpectedEOF, ErrProviderFailure)
	}
	registerTestAction(t, e, spec)
	run, err := nativeTestExecutor(t, e).Run(ctx, RunRequest{Ref: "workflows/main.yml"})
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrProviderFailure) || !strings.Contains(err.Error(), io.ErrUnexpectedEOF.Error()) || run.Status != RunStatusCanceled {
		t.Fatal(run, err)
	}
	retained, _, loadErr := store.Load(t.Context(), run.ID)
	if loadErr != nil || !strings.Contains(retained.Error, io.ErrUnexpectedEOF.Error()) || retained.Jobs["capture"].Status != RunStatusFailed {
		t.Fatal("independent failure lost at checkpoint", retained, loadErr)
	}
}

func TestExecutionFailureStatusRetainsOnlyContextSignalsAsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, errors.Join(context.Canceled, context.DeadlineExceeded)} {
		if executionFailureStatus(ctx, err) != RunStatusCanceled {
			t.Fatal(err)
		}
	}
	if executionFailureStatus(ctx, errors.Join(context.DeadlineExceeded, ErrProviderFailure)) != RunStatusFailed {
		t.Fatal("joined independent cause discarded")
	}
}
