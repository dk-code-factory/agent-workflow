package workflows

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

type orchestrationBoundary struct {
	entered                      chan struct{}
	release                      <-chan struct{}
	slots                        chan struct{}
	calls, active, peak, effects atomic.Int32
}

func (*orchestrationBoundary) CheckPolicy(runtimeexec.Policy) error        { return nil }
func (*orchestrationBoundary) CheckDefinitions(map[string]*Workflow) error { return nil }
func (b *orchestrationBoundary) RunCommand(ctx context.Context, r CommandRequest) (map[string]any, error) {
	b.calls.Add(1)
	active := b.active.Add(1)
	defer b.active.Add(-1)
	for old := b.peak.Load(); active > old && !b.peak.CompareAndSwap(old, active); old = b.peak.Load() {
	}
	if b.entered != nil {
		select {
		case b.entered <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if b.slots != nil {
		select {
		case b.slots <- struct{}{}:
			defer func() { <-b.slots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.effects.Add(1)
	return map[string]any{"stdout": r.StepID}, nil
}

func wideOrchestrationSource(kind string, width int) string {
	var out strings.Builder
	out.WriteString("jobs:\n")
	switch kind {
	case "jobs":
		for i := range width {
			fmt.Fprintf(&out, "  job_%04d:\n    steps: [{id: command, argv: [fake]}]\n", i)
		}
	case "branches":
		out.WriteString("  root:\n    steps:\n      - id: fork\n        parallel:\n")
		for i := range width {
			fmt.Fprintf(&out, "          - {id: child_%04d, argv: [fake]}\n", i)
		}
	case "nested":
		for i := range 4 {
			fmt.Fprintf(&out, "  job_%04d:\n    steps:\n      - id: fork\n        parallel:\n", i)
			for j := range width {
				fmt.Fprintf(&out, "          - {id: child_%04d, argv: [fake]}\n", j)
			}
		}
	}
	return out.String()
}

func TestOrchestrationWideQueuesCancelAndJoin(t *testing.T) {
	for _, kind := range []string{"jobs", "branches", "nested"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			root := t.TempDir()
			writeWorkflow(t, root, "main.yml", wideOrchestrationSource(kind, 1000))
			// Block the execution lease before starting, so no fake effect can
			// run. Orchestration must still have its own finite admission window.
			slots := make(chan struct{}, 1)
			slots <- struct{}{}
			b := &orchestrationBoundary{entered: make(chan struct{}, 1000), slots: slots}
			e := &Executor{WorkspaceDir: root, Boundary: b, Slots: slots, MaxParallel: 1}
			type result struct {
				run *Run
				err error
			}
			done := make(chan result, 1)
			go func() { run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"}); done <- result{run, err} }()
			joined := false
			defer func() {
				cancel()
				if !joined {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("failed test could not join executor")
					}
				}
			}()
			for range orchestrationWindow {
				select {
				case <-b.entered:
				case got := <-done:
					joined = true
					t.Fatalf("execution stopped before filling window: %v", got.err)
				case <-ctx.Done():
					t.Fatal("orchestration did not fill its independent window")
				}
			}
			cancel()
			select {
			case got := <-done:
				joined = true
				if got.err == nil || got.run == nil || got.run.Status != RunStatusCanceled {
					t.Fatalf("canceled result: %+v %v", got.run, got.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancellation did not join started orchestration")
			}
			if b.calls.Load() != orchestrationWindow || b.peak.Load() != orchestrationWindow || b.active.Load() != 0 || b.effects.Load() != 0 {
				t.Fatalf("calls=%d peak=%d active=%d effects=%d", b.calls.Load(), b.peak.Load(), b.active.Load(), b.effects.Load())
			}
		})
	}
}

func TestOrchestrationWideQueuesDrainAndKeepBranchOrder(t *testing.T) {
	for _, kind := range []string{"jobs", "branches", "nested"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			root := t.TempDir()
			writeWorkflow(t, root, "main.yml", wideOrchestrationSource(kind, 100))
			b := &orchestrationBoundary{}
			run, err := (&Executor{WorkspaceDir: root, Boundary: b}).Run(ctx, RunRequest{Ref: "workflows/main.yml"})
			want := int32(100)
			if kind == "nested" {
				want *= 4
			}
			if err != nil || run.Status != RunStatusSucceeded || b.effects.Load() != want || b.peak.Load() > orchestrationWindow {
				t.Fatalf("status=%s effects=%d peak=%d err=%v", run.Status, b.effects.Load(), b.peak.Load(), err)
			}
			if kind == "jobs" {
				if len(run.Jobs) != 100 {
					t.Fatalf("completed jobs=%d", len(run.Jobs))
				}
				return
			}
			for _, job := range run.Jobs {
				branches := job.Steps["fork"].Outputs["branches"].([]any)
				if len(branches) != 100 {
					t.Fatalf("branches=%d", len(branches))
				}
				for i, branch := range branches {
					got := branch.(map[string]any)
					if got["id"] != fmt.Sprintf("child_%04d", i) || got["status"] != RunStatusSucceeded {
						t.Fatalf("branch %d: %v", i, got)
					}
				}
			}
		})
	}
}

func TestOrchestrationReusableNestedCapacityOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	var source strings.Builder
	source.WriteString("jobs:\n")
	for i := range 64 {
		fmt.Fprintf(&source, "  call_%04d: {uses: workflows/child.yml}\n", i)
	}
	writeWorkflow(t, root, "main.yml", source.String())
	writeWorkflow(t, root, "child.yml", "on: {workflow_call: {}}\n"+wideOrchestrationSource("nested", 3))
	slots := make(chan struct{}, 1)
	b := &orchestrationBoundary{slots: slots}
	run, err := (&Executor{WorkspaceDir: root, Boundary: b, Slots: slots, MaxParallel: 1}).Run(ctx, RunRequest{Ref: "workflows/main.yml"})
	if err != nil || run.Status != RunStatusSucceeded || b.effects.Load() != 64*4*3 || len(slots) != 0 {
		t.Fatalf("run=%+v effects=%d slots=%d err=%v", run, b.effects.Load(), len(slots), err)
	}
}

func TestOrchestrationWideInputWaitReusesCompletedBranches(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	source := strings.Replace(wideOrchestrationSource("branches", 65), "        parallel:\n",
		"        parallel:\n          - {id: gate, uses: input/wait, with: {prompt: Choose, evidence-id: policy}}\n", 1)
	e, store := durableExecutor(t, source, nil)
	b := &orchestrationBoundary{slots: make(chan struct{}, 1)}
	e.Boundary = b
	run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
	if err != nil || run.Status != RunStatusWaiting || b.effects.Load() != 65 {
		t.Fatalf("waiting run=%+v effects=%d err=%v", run, b.effects.Load(), err)
	}
	gate := inputGate(t, store, run.ID)
	answerGate(t, store, gate)
	run, err = e.Resume(ctx, run.ID, nil, false)
	if err != nil || run.Status != RunStatusSucceeded || b.effects.Load() != 65 {
		t.Fatalf("resumed run=%+v effects=%d err=%v", run, b.effects.Load(), err)
	}
	if len(run.Jobs["root"].Steps["fork"].Outputs["branches"].([]any)) != 66 {
		t.Fatal("join lost queued branches after resume")
	}
	attempts, err := store.Attempts(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range attempts {
		if strings.HasPrefix(attempt.StepID, "child_") && attempt.Number != 1 {
			t.Fatalf("completed branch dispatched twice: %+v", attempt)
		}
	}
}
