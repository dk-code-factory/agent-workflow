package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkflowStatusWaitUnrelatedWritesDoNotDiscardTerminalProof(t *testing.T) {
	for _, external := range []bool{false, true} {
		t.Run(fmt.Sprint("external-", external), func(t *testing.T) {
			s, store, root, p, current, _ := workflowWaitFixture(t)
			if _, err := store.db.Exec("UPDATE runs SET status='succeeded',record=json_set(CAST(record AS TEXT),'$.status','succeeded'),updated='terminal' WHERE id=?", root.ID); err != nil {
				t.Fatal(err)
			}
			expected := workflowReadExpected(t, s.executor, store, root, p)
			writer := store.db
			if external {
				var err error
				writer, err = sql.Open("sqlite", filepath.Join(store.Dir, "state.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Close()
			}
			if _, err := writer.Exec("INSERT INTO invocations(id,run_id,generation,state,record,updated) VALUES('wait-noise',?,1,'running','{}',0)", root.ID); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			calls := 0
			value, err := store.waitDispatcherWorkflowStatus(ctx, root.ID, func() (*DispatchWorkflowStatus, error) {
				value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
				if err != nil {
					return nil, err
				}
				calls++
				// Every completed real proof is followed by unrelated invocation
				// bookkeeping, deterministically reproducing the old starvation.
				_, err = writer.ExecContext(ctx, "UPDATE invocations SET updated=updated+1 WHERE id='wait-noise'")
				return value, err
			})
			if err != nil || value == nil || !value.Terminal || !value.Succeeded || calls != 1 || current.calls.Load() != 2 {
				t.Fatal("unrelated writes discarded valid terminal proof", value, err, calls, current.calls.Load())
			}
		})
	}
}

func TestWorkflowStatusWaitConcurrentCountersStillWakeFreshProof(t *testing.T) {
	s, store, root, p, current, _ := workflowWaitFixture(t)
	expected := workflowReadExpected(t, s.executor, store, root, p)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	calls := 0
	value, err := store.waitDispatcherWorkflowStatus(ctx, root.ID, func() (*DispatchWorkflowStatus, error) {
		calls++
		value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
		if err == nil {
			// A non-scalar dependency changes after the exact proof fence.
			// Keeping the later counter as baseline would hide this change.
			_, err = store.db.ExecContext(ctx, "DELETE FROM admission_requests WHERE request_id=?", p.AdmissionRequestID())
			current.deny.Store(true)
		}
		return value, err
	})
	if value != nil || err == nil || errors.Is(err, context.DeadlineExceeded) || calls != 2 {
		t.Fatal("concurrent counters concealed a dependency change", value, err, calls)
	}
}

func TestWorkflowStatusWaitStableCheckpointChangesKeepWaiting(t *testing.T) {
	// The real SQLite fixture has goroutines outside this test's ownership.
	// Keep its I/O and the production ticker on one real clock, rather than
	// letting a synctest bubble jump while external database work is pending.
	s, store, root, p, current, _ := workflowWaitFixture(t)
	expected := workflowReadExpected(t, s.executor, store, root, p)
	original, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	originalEnd, _ := original.Deadline()
	var completed atomic.Int64
	waiting := make(chan int64, 1)
	ctx := workflowProofWaitContext{Context: original, completed: &completed, waiting: waiting}
	type completeProof struct {
		value    *DispatchWorkflowStatus
		sequence int64
		release  chan struct{}
	}
	proofs := make(chan completeProof)
	done := make(chan workflowWaitResult, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		value, err := store.waitDispatcherWorkflowStatus(ctx, root.ID, func() (*DispatchWorkflowStatus, error) {
			value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
			if err != nil {
				return nil, err
			}
			// The handoff acknowledges an actual completed typed proof. It
			// does not assume that the caller's next write lands on a tick or
			// that a blocked goroutine has already armed its next timer.
			proof := completeProof{value, completed.Add(1), make(chan struct{})}
			select {
			case proofs <- proof:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case <-proof.release:
				return value, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		done <- workflowWaitResult{value, err}
	}()
	defer func() { cancel(); <-joined }()
	awaitProof := func() completeProof {
		t.Helper()
		if end, ok := ctx.Deadline(); !ok || end != originalEnd {
			t.Fatal("proof replaced the original caller deadline", end, originalEnd)
		}
		select {
		case proof := <-proofs:
			close(proof.release)
			return proof
		case result := <-done:
			t.Fatal("wait returned before its next complete proof", result)
		case <-ctx.Done():
			t.Fatal("complete proof exceeded the original caller context", ctx.Err())
		}
		return completeProof{}
	}
	initial := awaitProof()
	if err := awaitWorkflowProofWait(ctx, waiting, initial.sequence, done); err != nil {
		t.Fatal(err)
	}
	for iteration := 1; iteration <= 2; iteration++ {
		if _, err := store.db.ExecContext(ctx, "UPDATE runs SET updated=? WHERE id=?", fmt.Sprint("stable-checkpoint-", iteration), root.ID); err != nil {
			t.Fatal(err)
		}
		proof := awaitProof()
		if !reflect.DeepEqual(initial.value, proof.value) {
			t.Fatal("checkpoint bookkeeping changed the complete typed payload", proof.value)
		}
		if err := awaitWorkflowProofWait(ctx, waiting, proof.sequence, done); err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-done:
			t.Fatal("identical complete payload produced another RPC response", result)
		default:
		}
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE runs SET status='waiting',record=json_set(CAST(record AS TEXT),'$.status','waiting'),updated='input-gate' WHERE id=?", root.ID); err != nil {
		t.Fatal(err)
	}
	if proof := awaitProof(); proof.value.Workflow.Status != RunStatusWaiting {
		t.Fatal("gate-driven change lacked its actual complete typed proof", proof.value)
	}
	result := <-done
	if result.err != nil || result.status == nil || result.status.Workflow.Status != RunStatusWaiting || current.calls.Load() < 8 {
		t.Fatal("actual gate-driven lifecycle change lacked fresh complete proofs", result, current.calls.Load())
	}
}

// workflowProofWaitContext only observes the real wait loop reaching its
// context select AFTER arming the ticker and settling a complete proof's scalar
// baseline. The original deadline, cancellation channel, errors and values are
// delegated without translation. SQL descendants and proof closures cannot arm
// this barrier; a notification grants no status or execution authority.
type workflowProofWaitContext struct {
	context.Context
	completed *atomic.Int64
	waiting   chan<- int64
}

func (c workflowProofWaitContext) Done() <-chan struct{} {
	done := c.Context.Done()
	var pcs [4]uintptr
	n := runtime.Callers(2, pcs[:])
	frame, _ := runtime.CallersFrames(pcs[:n]).Next()
	if frame.Function == "github.com/dk-code-factory/agent-workflow/pkg/workflows.(*SQLiteStore).waitDispatcherWorkflowStatus" {
		select {
		case c.waiting <- c.completed.Load():
		default:
		}
	}
	return done
}

func awaitWorkflowProofWait(ctx context.Context, waiting <-chan int64, minimum int64, done <-chan workflowWaitResult) error {
	for {
		select {
		case sequence, ok := <-waiting:
			if !ok {
				return fmt.Errorf("proof-wait observation closed")
			}
			if sequence >= minimum {
				return nil
			}
		case result := <-done:
			return fmt.Errorf("wait returned before its complete proof settled: %v", result)
		case <-ctx.Done():
			return fmt.Errorf("complete proof did not reach its wait within the original caller context: %w", ctx.Err())
		}
	}
}

func TestWorkflowProofWaitContextDelegatesOriginalAndRejectsUnrelatedCaller(t *testing.T) {
	type key struct{}
	token := new(int)
	original, cancel := context.WithTimeout(context.WithValue(t.Context(), key{}, token), 5*time.Second)
	defer cancel()
	var completed atomic.Int64
	waiting := make(chan int64, 1)
	ctx := workflowProofWaitContext{original, &completed, waiting}
	end, ok := original.Deadline()
	observed, observedOK := ctx.Deadline()
	if !ok || !observedOK || end != observed || ctx.Done() != original.Done() || ctx.Err() != nil || ctx.Value(key{}) != token {
		t.Fatal("observer replaced original context authority")
	}
	completed.Store(7)
	func() { _ = ctx.Done() }() // A descendant/fixture closure cannot claim loop readiness.
	select {
	case sequence := <-waiting:
		t.Fatal("unrelated caller forged timer-arm barrier", sequence)
	default:
	}
	cancel()
	if ctx.Done() != original.Done() || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("observer replaced original cancellation", ctx.Err())
	}
	if after, _ := ctx.Deadline(); after != end {
		t.Fatal("observer renewed original deadline", after, end)
	}
}

func TestWorkflowProofWaitBarrierRejectsStaleSequence(t *testing.T) {
	// This bubble owns only its channels/context, with no external SQLite or I/O.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		waiting := make(chan int64, 1)
		waiting <- 1
		done := make(chan workflowWaitResult)
		result := make(chan error, 1)
		go func() { result <- awaitWorkflowProofWait(ctx, waiting, 2, done) }()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatal("old wait notification released a later write", err)
		default:
		}
		waiting <- 2
		if err := <-result; err != nil {
			t.Fatal("matching proof was not acknowledged", err)
		}
		cancel()
		if err := awaitWorkflowProofWait(ctx, waiting, 3, done); !errors.Is(err, context.Canceled) {
			t.Fatal("barrier replaced original cancellation", err)
		}
	})
}

// Each barrier is AFTER the actual complete original-root proof and before the
// waiter's second scalar sample. Writers can therefore exercise advancement
// during reproof without holding a verifier callback's SQL transaction.
func TestWorkflowStatusWaitCheckpointChurnKeepsOneResponse(t *testing.T) {
	s, store, root, p, current, _ := workflowWaitFixture(t)
	expected := workflowReadExpected(t, s.executor, store, root, p)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type proof struct {
		value   *DispatchWorkflowStatus
		release chan struct{}
	}
	proofs := make(chan proof)
	done := make(chan workflowWaitResult, 1)
	var calls atomic.Int64
	go func() {
		value, err := store.waitDispatcherWorkflowStatus(ctx, root.ID, func() (*DispatchWorkflowStatus, error) {
			value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
			if err != nil {
				return nil, err
			}
			calls.Add(1)
			gate := proof{value: value, release: make(chan struct{})}
			select {
			case proofs <- gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case <-gate.release:
				return value, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		done <- workflowWaitResult{value, err}
	}()
	t.Cleanup(func() { cancel(); <-done })
	for iteration := 0; iteration < 4; iteration++ {
		var observed proof
		select {
		case observed = <-proofs:
		case result := <-done:
			done <- result
			t.Fatal("checkpoint advancement produced an identical RPC response", iteration, result)
		case <-ctx.Done():
			t.Fatal("fresh proof not joined", ctx.Err())
		}
		if observed.value.Terminal {
			t.Fatal("checkpoint-only write fabricated terminal state")
		}
		var err error
		if iteration == 3 {
			_, err = store.db.ExecContext(ctx, "UPDATE runs SET status='succeeded',record=json_set(CAST(record AS TEXT),'$.status','succeeded'),updated='terminal' WHERE id=?", root.ID)
		} else {
			_, err = store.db.ExecContext(ctx, "UPDATE runs SET updated=? WHERE id=?", fmt.Sprint("checkpoint-", iteration), root.ID)
		}
		if err != nil {
			t.Fatal("completed proof retained a writer-blocking cursor", err)
		}
		close(observed.release)
	}
	// The marker sampled after the terminal write is not a verified baseline:
	// a fifth complete proof must observe that actual terminal row itself.
	select {
	case observed := <-proofs:
		if !observed.value.Terminal || !observed.value.Succeeded {
			t.Fatal("later scalar marker concealed an unverified terminal write")
		}
		close(observed.release)
	case result := <-done:
		done <- result
		t.Fatal("unproved marker returned a result", result)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	result := <-done
	done <- result // Cleanup always joins the one owned waiter.
	if result.err != nil || result.status == nil || !result.status.Terminal || calls.Load() != 5 || current.calls.Load() != 10 {
		t.Fatal("single response did not derive from the fifth full proof", result, calls.Load(), current.calls.Load())
	}
}

func TestWorkflowStatusWaitReproofInjuriesRefuseImmediately(t *testing.T) {
	for _, injury := range []string{"owner", "corrupt", "member", "admission", "source", "policy"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, p, current, _ := workflowWaitFixture(t)
			expected := workflowReadExpected(t, s.executor, store, root, p)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			calls := 0
			value, err := store.waitDispatcherWorkflowStatus(ctx, root.ID, func() (*DispatchWorkflowStatus, error) {
				value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
				if err != nil {
					return nil, err
				}
				calls++
				if calls != 1 {
					t.Fatal("hard injury became successful reproof", injury)
				}
				switch injury {
				case "owner":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET owner='foreign' WHERE id=?", root.ID)
				case "corrupt":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot='{' WHERE id=?", root.ID)
				case "member":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot='{' WHERE origin_id=? AND id<>?", root.ID, root.ID)
				case "admission":
					_, err = store.db.ExecContext(ctx, "DELETE FROM admission_requests WHERE request_id=?", p.AdmissionRequestID())
				case "source":
					_, err = store.db.ExecContext(ctx, "DELETE FROM run_helper_assets WHERE run_id=?", root.ID)
				case "policy":
					current.deny.Store(true)
				}
				if err == nil {
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET updated='changed' WHERE id=?", root.ID)
				}
				if err != nil {
					return nil, err
				}
				return value, nil
			})
			if err == nil || value != nil || errors.Is(err, context.DeadlineExceeded) || calls != 1 {
				t.Fatal("hard reproof injury returned stale authority or waited out caller", value, err, calls)
			}
		})
	}
}

func TestWorkflowStatusWaitContinuousChurnExpiresOriginalContext(t *testing.T) {
	s, store, root, p, _, _ := workflowWaitFixture(t)
	expected := workflowReadExpected(t, s.executor, store, root, p)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	calls := 0
	value, err := store.waitDispatcherWorkflowStatus(ctx, root.ID, func() (*DispatchWorkflowStatus, error) {
		value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
		if err != nil {
			return nil, err
		}
		calls++
		_, err = store.db.ExecContext(ctx, "UPDATE runs SET updated=? WHERE id=?", fmt.Sprint("checkpoint-", calls), root.ID)
		return value, err
	})
	if value != nil || !errors.Is(err, context.DeadlineExceeded) || calls < 2 {
		t.Fatal("continuous full-proof invalidation renewed caller or leaked a result", value, err, calls)
	}
}
