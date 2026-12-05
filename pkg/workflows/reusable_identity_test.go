package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestReusableChildCollisionExecutesEveryIteration(t *testing.T) {
	var calls []string
	executor, _ := durableExecutor(t, `jobs:
  task1:
    uses: workflows/child.yml
    with: {value: 101}
  task:
    needs: [task1]
    uses: workflows/child.yml
    with: {value: '${{ iteration.number }}'}
    repeat: {max-attempts: 11, until: '${{ iteration.number == 11 }}'}
`, agentFunc(func(_ context.Context, request AgentRequest) (map[string]any, error) {
		calls = append(calls, request.Prompt)
		return map[string]any{"text": request.Prompt}, nil
	}))
	writeWorkflow(t, executor.WorkspaceDir, "child.yml", `on:
  workflow_call:
    inputs: {value: {type: number}}
    outputs: {text: {value: '${{ jobs.work.outputs.text }}'}}
jobs:
  work:
    outputs: {text: '${{ steps.work.outputs.text }}'}
    steps: [{id: work, uses: agent/run, with: {agent: reviewer.yaml, prompt: 'value=${{ inputs.value }}'}}]
`)
	ctx := context.Background()
	run, err := nativeTestExecutor(t, executor).Run(ctx, RunRequest{Ref: "workflows/main.yml"})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 12 || run.Jobs["task"].Outputs["text"] != "value=11" || run.Jobs["task1"].Outputs["text"] != "value=101" {
		t.Fatal(calls, run.Jobs)
	}
	if _, err := executor.Resume(ctx, run.ID, nil, false); err != nil || len(calls) != 12 {
		t.Fatal("completed resume", err, calls)
	}
	seen := map[string]bool{}
	for _, job := range []string{"a", "a1", "a11", "task", "task1"} {
		for iteration := 1; iteration <= 100; iteration++ {
			id := reusableChildID(run.ID, job, iteration)
			if seen[id] {
				t.Fatal("ambiguous child ID", job, iteration)
			}
			seen[id] = true
		}
	}
	if reusableChildID(run.ID, "task1", 1) != legacyReusableChildID(run.ID, "task1", 1) {
		t.Fatal("static-call identity changed")
	}
}

type reusableLookupJournal struct {
	Journal
	entries map[string]struct {
		run      *Run
		snapshot Snapshot
	}
}

func (j reusableLookupJournal) Load(_ context.Context, id string) (*Run, Snapshot, error) {
	if entry, ok := j.entries[id]; ok {
		return entry.run, entry.snapshot, nil
	}
	return nil, Snapshot{}, sql.ErrNoRows
}

func TestReusableLegacyReceiptRequiresMatchingCallEdge(t *testing.T) {
	const parent = "parent"
	for _, scenario := range []string{"matching legacy", "foreign collision", "unqualified legacy", "changed current edge"} {
		t.Run(scenario, func(t *testing.T) {
			edge := &reusableInvocation{ParentRunID: parent, JobID: "task", Iteration: 11}
			id := legacyReusableChildID(parent, "task", 11)
			switch scenario {
			case "foreign collision":
				edge.JobID = "task1"
				edge.Iteration = 1
			case "unqualified legacy":
				edge = nil
			case "changed current edge":
				id = reusableChildID(parent, "task", 11)
				edge.JobID = "other"
			}
			journal := reusableLookupJournal{entries: map[string]struct {
				run      *Run
				snapshot Snapshot
			}{id: {&Run{ID: id, Status: RunStatusSucceeded, WorkflowRef: "workflows/child.yml"}, Snapshot{ReusableInvocation: edge}}}}
			run, _, err := loadReusableChild(context.Background(), journal, parent, "task", 11)
			switch scenario {
			case "matching legacy":
				if err != nil || run.ID != id {
					t.Fatal(run, err)
				}
			case "foreign collision":
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("foreign invocation adopted", run, err)
				}
			default:
				if !errors.Is(err, ErrActionIntegrity) {
					t.Fatal("unproven invocation adopted", run, err)
				}
			}
		})
	}
}

func TestReusableChangedInputsDoNotReturnCompletedOutputs(t *testing.T) {
	retried := false
	var summaries []string
	executor, _ := iterationExecutor(t, agentFunc(func(_ context.Context, request AgentRequest) (map[string]any, error) {
		if request.Prompt == "retry" && !retried {
			return nil, ErrUsageExhausted
		}
		if strings.HasPrefix(request.Prompt, "complete=") {
			summaries = append(summaries, request.Prompt)
		}
		return map[string]any{"text": request.Prompt}, nil
	}))
	writeWorkflow(t, executor.WorkspaceDir, "main.yml", iterationSource+`  summary:
    needs: [review]
    uses: workflows/summary.yml
    with: {complete: '${{ needs.review.outputs.complete }}'}
`)
	writeWorkflow(t, executor.WorkspaceDir, "summary.yml", `on:
  workflow_call:
    inputs: {complete: {type: boolean}}
    outputs: {text: {value: '${{ jobs.work.outputs.text }}'}}
jobs:
  work:
    outputs: {text: '${{ steps.work.outputs.text }}'}
    steps: [{id: work, uses: agent/run, with: {agent: reviewer.yaml, prompt: 'complete=${{ inputs.complete }}'}}]
`)
	ctx := context.Background()
	run, err := nativeTestExecutor(t, executor).Run(ctx, iterationRequest("retry"))
	if err != nil || run.Status != RunStatusSucceeded || fmt.Sprint(summaries) != "[complete=false]" {
		t.Fatal(run, summaries, err)
	}
	retried = true
	resumed, err := executor.Resume(ctx, run.ID, nil, true)
	if !errors.Is(err, ErrActionIntegrity) || resumed == nil || resumed.Status != RunStatusNeedsAttention || len(summaries) != 1 {
		t.Fatal("changed inputs reused completed child", resumed, summaries, err)
	}
	if !strings.Contains(resumed.Jobs["summary"].Error, "reusable workflow inputs or definition changed") {
		t.Fatal(resumed.Jobs["summary"])
	}
}
