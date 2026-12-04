package workflows

import (
	"context"
	"errors"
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
			observations := make(chan orchestrationObservation, 128)
			var snapshots atomic.Int32
			ctx = context.WithValue(ctx, orchestrationObserverKey{}, func(observation orchestrationObservation) {
				if observation.phase == "snapshot" {
					snapshots.Add(1)
					return
				}
				select {
				case observations <- observation:
				case <-ctx.Done():
				}
			})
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
			// Wait for each scheduler to finish its initial admission pass.
			// Effects are blocked, so no completion can reopen a window. An eager
			// scheduler must report its full fan-out here before cancellation can
			// hide late workers behind the leaf's context guards.
			passes := 1
			if kind == "nested" {
				passes = 5 // one job scheduler and four parallel-block schedulers
			}
			for range passes {
				select {
				case observed := <-observations:
					wantWidth, wantActive := 1000, orchestrationWindow
					if kind == "nested" {
						if observed.kind == "jobs" {
							wantWidth, wantActive = 4, 4
						} else {
							wantActive = orchestrationWindow / 4
						}
					}
					if observed.phase != "wait" || observed.width != wantWidth || observed.active != wantActive {
						t.Fatalf("completed admission pass: %+v; want width=%d active=%d", observed, wantWidth, wantActive)
					}
				case got := <-done:
					joined = true
					t.Fatalf("execution stopped before admission observation: %v", got.err)
				case <-ctx.Done():
					t.Fatal("scheduler did not reach its completion wait")
				}
			}
			wantSnapshots := int32(orchestrationWindow)
			if kind == "jobs" {
				wantSnapshots = 0
			}
			if snapshots.Load() != wantSnapshots {
				t.Fatalf("private contexts before cancellation=%d; want %d", snapshots.Load(), wantSnapshots)
			}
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

func TestOrchestrationWideFailureAggregateDepth(t *testing.T) {
	const width = 1000
	marker := errors.New("first branch failed")
	storage := &runtimeexec.StorageError{Err: errors.New("write failed")}
	first := errors.Join(marker, storage)
	calls := 0
	e := &Executor{Boundary: &scriptedCommandBoundary{run: func(context.Context, CommandRequest) (map[string]any, error) {
		calls++
		return nil, first
	}}}
	step := Step{ID: "fork", Parallel: make([]Step, width)}
	for i := range step.Parallel {
		step.Parallel[i] = Step{ID: fmt.Sprint("child_", i), Argv: []string{"fake"}}
	}
	// A single admitted branch fails independently; all later declarations
	// retain their cancellation placeholders without dispatching effects.
	ctx := context.WithValue(t.Context(), orchestrationAllowanceKey{}, 1)
	result, err := e.executeStepBlock(ctx, step, "fork", expressionContext{Steps: map[string]StepExecution{}}, RunRequest{}, nil)
	var gotStorage *runtimeexec.StorageError
	if calls != 1 || !errors.Is(err, marker) || !errors.Is(err, context.Canceled) || !errors.As(err, &gotStorage) || gotStorage != storage {
		t.Fatalf("aggregate lost independent causes: calls=%d error=%v", calls, err)
	}
	want := first.Error() + strings.Repeat("\n"+context.Canceled.Error(), width-1)
	if err.Error() != want || result.Error != want || result.FailureClass != "storage" {
		t.Fatal("aggregate diagnostics or declaration order changed")
	}
	if got := strings.Join(result.FailureIdentities, ","); got != "canceled,runtime_storage" {
		t.Fatalf("aggregate identities=%s", got)
	}
	var depth func(error) int
	depth = func(cause error) int {
		maxChild := 0
		if joined, ok := cause.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				maxChild = max(maxChild, depth(child))
			}
		} else if wrapped, ok := cause.(interface{ Unwrap() error }); ok && wrapped.Unwrap() != nil {
			maxChild = depth(wrapped.Unwrap())
		}
		return 1 + maxChild
	}
	// Permit wrapper changes, but reject a chain whose depth grows with width:
	// classification and identity scans would repeatedly traverse its prefixes.
	if got := depth(err); got > 8 {
		t.Fatalf("aggregate depth=%d for %d branches", got, width)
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
