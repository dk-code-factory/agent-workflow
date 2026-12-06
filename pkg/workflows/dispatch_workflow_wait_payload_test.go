package workflows

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkflowStatusWaitStableCheckpointChangesKeepWaiting(t *testing.T) {
	// Keep the fixture's live Unix listener outside the clock bubble: real
	// listener I/O is intentionally not a synctest-durable blocked operation.
	s, store, root, p, current, _ := workflowWaitFixture(t)
	expected := workflowReadExpected(t, s.executor, store, root, p)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		proofs := make(chan *DispatchWorkflowStatus)
		done := make(chan workflowWaitResult, 1)
		go func() {
			value, err := store.waitDispatcherWorkflowStatus(ctx, root.ID, func() (*DispatchWorkflowStatus, error) {
				value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
				if err != nil {
					return nil, err
				}
				// Acknowledge the completed typed proof, rather than assuming
				// external SQLite work completes on one exact ticker boundary.
				select {
				case proofs <- value:
					return value, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			done <- workflowWaitResult{value, err}
		}()
		awaitProof := func() *DispatchWorkflowStatus {
			t.Helper()
			select {
			case value := <-proofs:
				return value
			case result := <-done:
				t.Fatal("wait returned before its next complete proof", result)
			case <-ctx.Done():
				t.Fatal("complete proof exceeded the original caller context", ctx.Err())
			}
			return nil
		}
		initial := awaitProof()
		synctest.Wait() // Let that completed proof establish its scalar baseline.
		for iteration := 1; iteration <= 2; iteration++ {
			if _, err := store.db.ExecContext(ctx, "UPDATE runs SET updated=? WHERE id=?", fmt.Sprint("stable-checkpoint-", iteration), root.ID); err != nil {
				t.Fatal(err)
			}
			if value := awaitProof(); !reflect.DeepEqual(initial, value) {
				t.Fatal("checkpoint bookkeeping changed the complete typed payload", value)
			}
			synctest.Wait()
			select {
			case result := <-done:
				t.Fatal("identical complete payload produced another RPC response", result)
			default:
			}
		}
		if _, err := store.db.ExecContext(ctx, "UPDATE runs SET status='waiting',record=json_set(CAST(record AS TEXT),'$.status','waiting'),updated='input-gate' WHERE id=?", root.ID); err != nil {
			t.Fatal(err)
		}
		if value := awaitProof(); value.Workflow.Status != RunStatusWaiting {
			t.Fatal("gate-driven change lacked its actual complete typed proof", value)
		}
		result := <-done
		if result.err != nil || result.status == nil || result.status.Workflow.Status != RunStatusWaiting || current.calls.Load() < 8 {
			t.Fatal("actual gate-driven lifecycle change lacked fresh complete proofs", result, current.calls.Load())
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
