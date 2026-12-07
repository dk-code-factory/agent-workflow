package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// This verifier performs the actual installed proof first. Its test-only write
// is a genuine fenced checkpoint publication at the existing verifier boundary.
type checkpointReadVerifier struct {
	NativePlanVerifier
	calls int
	first string
	seen  map[string]int
	write func(context.Context, int) error
}

func (v *checkpointReadVerifier) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	v.calls++
	if v.seen == nil {
		v.seen = map[string]int{}
	}
	if v.first == "" {
		v.first = run.ID
	}
	v.seen[run.ID]++
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	return v.write(ctx, v.calls)
}
func installCheckpointReadVerifier(s *taskStateService, write func(context.Context, int) error) *checkpointReadVerifier {
	v := &checkpointReadVerifier{NativePlanVerifier: s.store.currentNativePlanVerifier(), write: write}
	s.store.nativePlanMu.Lock()
	s.store.nativePlanEngine = v
	s.store.nativePlanMu.Unlock()
	return v
}
func checkpointReadSave(ctx context.Context, s *taskStateService, id string, number int) error {
	var record, snapshot []byte
	var generation int64
	var owner string
	if err := s.store.db.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner FROM runs WHERE id=?", id).Scan(&record, &snapshot, &generation, &owner); err != nil {
		return err
	}
	run, _, err := decodeNativePlanCheckpoint(record, snapshot, generation, owner, true)
	if err != nil {
		return err
	}
	run.Error = fmt.Sprintf("test checkpoint observation %d", number)
	if err = s.store.Save(ctx, run); err != nil {
		return err
	}
	var next, nextSnapshot []byte
	var nextGeneration int64
	var nextOwner string
	if err = s.store.db.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner FROM runs WHERE id=?", id).Scan(&next, &nextSnapshot, &nextGeneration, &nextOwner); err != nil {
		return err
	}
	if bytes.Equal(record, next) || !bytes.Equal(snapshot, nextSnapshot) || generation != nextGeneration || owner != nextOwner {
		return fmt.Errorf("checkpoint write changed physical identity or failed to advance bytes")
	}
	return nil
}
func TestHelperCheckpointReadCurrentRunRestartsWholeProof(t *testing.T) {
	s, _, run, base, ac := currentRunFixture(t)
	ctx, cancel := context.WithTimeout(base, 10*time.Second)
	defer cancel()
	v := installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
		if n == 1 {
			return checkpointReadSave(ctx, s, run.ID, n)
		}
		return nil
	})
	d, revoke, err := s.capability(ctx, "validate_checkpoint", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	code, raw := taskStateRPC(t, s, d.Token, `{"operation":"get_current_run"}`)
	var got HelperCurrentRun
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.RootRunID != run.ID || got.OriginalAction.AttemptID != ac.AttemptID || v.calls < 2 {
		t.Fatalf("full fresh checkpoint proof: HTTP=%d calls=%d body=%s", code, v.calls, raw)
	}
}
func TestHelperCheckpointReadPriorFinalizerRestartsWholeProof(t *testing.T) {
	checked := false
	e, _, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		if ac.StepID == "close" {
			_, err := s.nativeHandles(ctx, invocation, true)
			return err
		}
		baseline, err := s.readHelperPriorFinalizer(ctx, invocation)
		if err != nil {
			return err
		}
		v := installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
			if n == 1 {
				return checkpointReadSave(ctx, s, ac.RunID, n)
			}
			return nil
		})
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		code, raw := taskStateRPC(t, s, d.Token, priorFinalizerQuery)
		var got HelperPriorFinalizerEvidence
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.FinalizerAction != baseline.FinalizerAction || !JSONValuesEqual(got.NativeHandles, baseline.NativeHandles) || v.calls < 3 {
			return fmt.Errorf("prior fresh proof HTTP=%d calls=%d: %s", code, v.calls, raw)
		}
		checked = true
		return nil
	}, nativeHandleStage, priorProofSingleAssessment)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, checked, err)
	}
}
func TestHelperCheckpointReadOriginalTypedFailureIsNotAuthority(t *testing.T) {
	s, _, run, base, ac := currentRunFixture(t)
	ctx, cancel := context.WithTimeout(base, 10*time.Second)
	defer cancel()
	v := installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
		if n == 1 {
			return checkpointReadSave(ctx, s, run.ID, n)
		}
		return nil
	})
	got, err := s.store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
	if got != nil || !errors.Is(err, errHelperObservationAdvanced) || v.calls != 1 {
		t.Fatal("original method must refuse typed changed cut", got, err, v.calls)
	}
}

func checkpointReadFixture(t *testing.T, operation string, check func(context.Context, *taskStateService, ActionContext) error) {
	t.Helper()
	if operation == "get_current_run" {
		s, _, _, base, ac := currentRunFixture(t)
		ctx, cancel := context.WithTimeout(base, 10*time.Second)
		defer cancel()
		if err := check(ctx, s, ac); err != nil {
			t.Fatal(err)
		}
		return
	}
	checked := false
	var checkErr error
	e, _, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if ac.StepID == "close" {
			_, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, true)
			return err
		}
		checkErr = check(ctx, s, ac)
		checked = true
		return checkErr
	}, nativeHandleStage, priorProofSingleAssessment)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := e.Run(ctx, req)
	// Deliberate hard SQL injuries may invalidate later interpreter publication.
	// They cannot bypass the authenticated read assertion inside the callback.
	if !checked {
		t.Fatal("prior read not reached", err)
	}
	if checkErr != nil {
		t.Fatal(checkErr)
	}
}
func TestHelperCheckpointReadHardPhysicalAndSameTextErrorsNeverRestart(t *testing.T) {
	for _, operation := range []string{"get_current_run", "get_current_prior_finalizer_v1"} {
		for _, injury := range []string{"owner", "generation", "membership", "source", "same-text"} {
			t.Run(operation+"/"+injury, func(t *testing.T) {
				checkpointReadFixture(t, operation, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
					v := installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
						if n != 1 {
							return nil
						}
						switch injury {
						case "owner":
							_, err := s.store.db.ExecContext(ctx, "UPDATE runs SET owner='foreign-owner' WHERE id=?", ac.RunID)
							return err
						case "generation":
							_, err := s.store.db.ExecContext(ctx, "UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID)
							return err
						case "membership":
							_, err := s.store.db.ExecContext(ctx, "DELETE FROM runs WHERE id=?", ac.RunID)
							return err
						case "source":
							return fmt.Errorf("installed source verification refuses")
						default:
							return errors.New(errHelperObservationAdvanced.Error())
						}
					})
					d, revoke, err := s.capability(ctx, "execute", ac)
					if err != nil {
						return err
					}
					defer revoke()
					code, raw := taskStateRPC(t, s, d.Token, `{"operation":"`+operation+`"}`)
					if code != http.StatusConflict || v.seen[v.first] != 1 {
						return fmt.Errorf("hard %s retried HTTP=%d calls=%d %s", injury, code, v.calls, raw)
					}
					return nil
				})
			})
		}
	}
}
func TestHelperCheckpointReadFreshPolicyAfterAdvanceStillRefuses(t *testing.T) {
	for _, operation := range []string{"get_current_run", "get_current_prior_finalizer_v1"} {
		t.Run(operation, func(t *testing.T) {
			checkpointReadFixture(t, operation, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				denied := false
				var v *checkpointReadVerifier
				v = installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
					if n == 1 {
						return checkpointReadSave(ctx, s, ac.RunID, n)
					}
					if v.seen[v.first] > 1 {
						denied = true
						return fmt.Errorf("fresh installed policy refusal")
					}
					return nil
				})
				d, revoke, err := s.capability(ctx, "execute", ac)
				if err != nil {
					return err
				}
				defer revoke()
				code, raw := taskStateRPC(t, s, d.Token, `{"operation":"`+operation+`"}`)
				if code != http.StatusConflict || v.seen[v.first] != 2 || !denied || !bytes.Contains(raw, []byte("invalid_retained_native_plan")) {
					return fmt.Errorf("fresh policy skipped HTTP=%d calls=%d %s", code, v.calls, raw)
				}
				return nil
			})
		})
	}
}
func TestHelperCheckpointReadCancellationAndDeadlineStopRestarts(t *testing.T) {
	for _, operation := range []string{"get_current_run", "get_current_prior_finalizer_v1"} {
		for _, injury := range []string{"cancel", "deadline"} {
			t.Run(operation+"/"+injury, func(t *testing.T) {
				checkpointReadFixture(t, operation, func(base context.Context, s *taskStateService, ac ActionContext) error {
					ctx, cancel := context.WithCancel(base)
					defer cancel()
					if injury == "deadline" {
						ctx, cancel = context.WithTimeout(base, time.Second)
						defer cancel()
					}
					originalEnd, _ := ctx.Deadline()
					var v *checkpointReadVerifier
					v = installCheckpointReadVerifier(s, func(read context.Context, n int) error {
						end, ok := read.Deadline()
						if !ok || end != originalEnd {
							return fmt.Errorf("original context deadline changed")
						}
						if n == 1 {
							return checkpointReadSave(read, s, ac.RunID, n)
						}
						if v.seen[v.first] < 2 {
							return nil
						}
						if injury == "cancel" {
							cancel()
						} else {
							<-read.Done()
						}
						return nil
					})
					got, err := s.readHelperIdentityCheckpoint(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, operation)
					if got != nil || err == nil || ctx.Err() == nil || v.seen[v.first] != 2 {
						return fmt.Errorf("cancellation escaped original end: value=%v error=%v calls=%d", got, err, v.calls)
					}
					return nil
				})
			})
		}
	}
}
func TestHelperCheckpointReadUnboundedContextNeverRestarts(t *testing.T) {
	s, _, run, ctx, ac := currentRunFixture(t)
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("fixture must provide an unbounded context")
	}
	v := installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
		if n == 1 {
			return checkpointReadSave(ctx, s, run.ID, n)
		}
		return fmt.Errorf("unbounded read restarted")
	})
	got, err := s.readHelperIdentityCheckpoint(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, "get_current_run")
	if got != nil || !errors.Is(err, errHelperObservationAdvanced) || v.calls != 1 {
		t.Fatal(got, err, v.calls)
	}
}
func TestHelperCheckpointReadClientDisconnectCancelsActualUnixRequest(t *testing.T) {
	s, _, run, base, ac := currentRunFixture(t)
	ctx, cancel := context.WithTimeout(base, 10*time.Second)
	defer cancel()
	entered, exited := make(chan struct{}), make(chan struct{})
	v := installCheckpointReadVerifier(s, func(ctx context.Context, n int) error {
		if n == 1 {
			return checkpointReadSave(ctx, s, run.ID, n)
		}
		close(entered)
		<-ctx.Done()
		close(exited)
		return ctx.Err()
	})
	d, revoke, err := s.capability(ctx, "execute", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	request, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	done := make(chan error, 1)
	go func() {
		_, _, err := taskStateRPCRequest(request, s, d.Token, `{"operation":"get_current_run"}`)
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("retry was not entered")
	}
	disconnect()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("disconnected request succeeded")
		}
	case <-ctx.Done():
		t.Fatal("client did not join")
	}
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("server proof did not stop")
	}
	if v.calls != 2 {
		t.Fatal("proof continued after disconnect", v.calls)
	}
}

func TestHelperCheckpointReadPriorActiveWriterRemainsHard(t *testing.T) {
	checkpointReadFixture(t, "get_current_prior_finalizer_v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		baseline, err := s.readHelperPriorFinalizer(ctx, invocation)
		if err != nil {
			return err
		}
		id := baseline.NativeHandles.Handles[0].Agent
		v := installCheckpointReadVerifier(s, func(context.Context, int) error { return nil })
		s.executor.Workers.mu.Lock()
		s.executor.Workers.active[id] = func() {}
		s.executor.Workers.mu.Unlock()
		defer func() {
			s.executor.Workers.mu.Lock()
			delete(s.executor.Workers.active, id)
			s.executor.Workers.mu.Unlock()
		}()
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		code, raw := taskStateRPC(t, s, d.Token, priorFinalizerQuery)
		if code != http.StatusConflict || !bytes.Contains(raw, []byte("native assessment writer is active")) || v.seen[v.first] > 2 {
			return fmt.Errorf("active native writer guard changed HTTP=%d proofs=%v %s", code, v.seen, raw)
		}
		return nil
	})
}
