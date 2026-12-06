package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type continuationBeforePrepareCut struct {
	*nativeContinuationBoundary
	cut bool
}

func (b *continuationBeforePrepareCut) RunContainerAction(ctx context.Context, req ContainerActionRequest) (ContainerActionResponse, error) {
	if !b.cut && req.Phase == "bindings" && req.Context.JobID == "prepare" {
		b.cut = true
		return ContainerActionResponse{}, fmt.Errorf("fixture cut before admitted continuation")
	}
	return b.nativeContinuationBoundary.RunContainerAction(ctx, req)
}

func continuationOriginalEnd(t *testing.T, ctx context.Context) (context.Context, context.CancelFunc, *CallerDeadline) {
	t.Helper()
	tick, err := helperMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	end, err := CaptureCallerDeadline(tick + int64(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	bounded, cancel, err := WithOriginalCallerDeadline(ctx, end)
	if err != nil {
		t.Fatal(err)
	}
	return bounded, cancel, end
}

func TestClosedNativeContinuationActualResumeCuts(t *testing.T) {
	for _, cut := range []string{"phase_completed", "committed-producer"} {
		t.Run(cut, func(t *testing.T) {
			observations := []*HelperNativeContinuationEvidence{}
			var retainedWorker *Worker
			var stop context.CancelFunc
			var joined <-chan struct{}
			e, store, boundary, req := nativeContinuationFixtureOwned(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				out, err := continuationRPC(ctx, s, ac)
				if err == nil {
					if retainedWorker != nil && len(observations) == 0 {
						actual, readErr := s.executor.Workers.Get(ctx, out.CurrentRun.RootRunID, out.Agent)
						want := *retainedWorker
						want.Status = "idle"
						// Existing reopen compatibility binds an absent owner to this same
						// original worker; it creates no provider session or allowance.
						if want.SessionOwnerID == "" {
							want.SessionOwnerID = want.ID
						}
						if readErr != nil || actionHash(actual) != actionHash(want) {
							return fmt.Errorf("reopening changed original worker fields: %v", readErr)
						}
					}
					observations = append(observations, out)
				}
				return err
			}, func(cancel context.CancelFunc, done <-chan struct{}) { stop, joined = cancel, done })
			preparePositiveContinuationFixture(t, e)
			if cut == "phase_completed" {
				if _, err := store.db.Exec(`CREATE TRIGGER continuation_reopen_lost_completion BEFORE UPDATE OF status ON attempts WHEN OLD.job_id='initial' AND OLD.step_id='task' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'fixture lost native completion'); END`); err != nil {
					t.Fatal(err)
				}
			} else {
				e.Boundary = &continuationBeforePrepareCut{nativeContinuationBoundary: boundary}
			}
			ctx, cancel, end := continuationOriginalEnd(t, t.Context())
			defer cancel()
			req.callerDeadline = end
			run, err := e.Run(ctx, req)
			if err == nil || run == nil || len(observations) != 0 {
				t.Fatal("missing pre-continuation cut", run, err, observations)
			}
			workers, err := e.Workers.List(ctx, run.ID)
			if err != nil || len(workers) != 1 || workers[0].Status != "closed" || workers[0].Remaining != 4 {
				t.Fatal("original worker not authoritatively stopped", workers, err)
			}
			original := workers[0]
			retainedWorker = &original
			messages, err := e.Workers.Messages(ctx, run.ID, original.ID)
			if err != nil || len(messages) != 1 || messages[0].Status != RunStatusSucceeded {
				t.Fatal(messages, err)
			}
			originalMessage := actionHash(messages[0])
			if cut == "phase_completed" {
				if _, err = store.db.Exec("DROP TRIGGER continuation_reopen_lost_completion"); err != nil {
					t.Fatal(err)
				}
			}
			// Join the original manager and reopen the actual SQLite workspace. Neither
			// in-memory producer receipts nor a second competing mailbox may aid resume.
			stop()
			select {
			case <-joined:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			verifier := store.currentNativePlanVerifier()
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			fresh, err := OpenSQLite(store.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer fresh.Close()
			fresh.configureNativePlanVerifier(verifier)
			manager := &WorkerManager{Store: fresh, Factory: e.Workers.Factory, Slots: e.Slots}
			if err = manager.Init(ctx); err != nil {
				t.Fatal(err)
			}
			serve, stopFresh := context.WithCancel(ctx)
			defer stopFresh()
			done := make(chan struct{})
			go func() { defer close(done); manager.Serve(serve) }()
			defer func() {
				stopFresh()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("fresh manager failed to join")
				}
			}()
			e.Store, e.Workers, e.BeforeFinalize = fresh, manager, manager.StopRun
			resumed, err := e.Resume(ctx, run.ID, nil, true)
			if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || len(observations) != 3 {
				t.Fatal("same original continuation recovery", resumed, err, len(observations))
			}
			for i, out := range observations {
				if out.Agent != original.ID || out.SessionFingerprint != NativeTaskSessionFingerprint(original.SessionID) || out.Worker.RemainingTurns != 4-i || out.Latest.Generation >= out.CurrentRun.RuntimeOwner.Generation && i == 0 || out.Original.InvocationID != messages[0].ID {
					t.Fatal("original identity/remaining history changed", i, out)
				}
			}
			if cut == "phase_completed" && observations[0].Original.SelectedAttemptID == observations[0].Original.MessageOwnerAttemptID {
				t.Fatal("lost completion did not reuse original authoritative message")
			}
			finalMessages, err := manager.Messages(ctx, run.ID, original.ID)
			if err != nil || len(finalMessages) != 4 || actionHash(finalMessages[0]) != originalMessage {
				t.Fatal("replayed or rewrote original message", finalMessages, err)
			}
			for _, message := range finalMessages {
				if message.Result.SessionID != original.SessionID {
					t.Fatal("created a replacement session", message)
				}
			}
			finalWorkers, err := manager.List(ctx, run.ID)
			if err != nil || len(finalWorkers) != 1 || finalWorkers[0].Remaining != 1 || finalWorkers[0].TaskTurns != 5 || finalWorkers[0].SessionID != original.SessionID || finalWorkers[0].Status != "closed" {
				t.Fatal("session/budget/finalization changed", finalWorkers, err)
			}
			_, snap, err := fresh.Load(ctx, run.ID)
			if err != nil || snap.CallerDeadline == nil || *snap.CallerDeadline != *end {
				t.Fatal("original deadline changed", snap.CallerDeadline, err)
			}
		})
	}
}

// Retain exact source shape controls independently from helper input hints.
func TestClosedNativeContinuationNonConsumerDoesNotReopen(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, step := range []Step{{}, {Argv: []string{"check_prepare"}, Input: map[string]any{"agent": "other"}}} {
		if err := (&Executor{}).prepareClosedNativeContinuation(ctx, step, ActionContext{}, json.RawMessage(`{"agent":"foreign"}`)); err != nil {
			t.Fatal("unrelated helper acquired lifecycle authority", err)
		}
	}
}

type continuationReopenInjuryBoundary struct {
	*nativeContinuationBoundary
	injury    func(context.Context, ActionContext) error
	injured   bool
	injuryErr error
}

func (b *continuationReopenInjuryBoundary) RunContainerAction(ctx context.Context, req ContainerActionRequest) (ContainerActionResponse, error) {
	if !b.injured && req.Phase == "bindings" && req.Context.JobID == "prepare" {
		b.injured = true
		b.injuryErr = b.injury(ctx, req.Context)
		if b.injuryErr != nil {
			return ContainerActionResponse{}, b.injuryErr
		}
	}
	return b.nativeContinuationBoundary.RunContainerAction(ctx, req)
}

func TestClosedNativeContinuationRecoveryRefusesUnsafeOriginal(t *testing.T) {
	for _, injury := range []string{"exhausted", "uncertain", "failure", "session", "definition", "active", "pending-mailbox", "native-handle-closed", "managed-hold", "tool-dispatched", "invocation-unclean", "finalizing", "foreign-admission", "changed-original-end", "current-policy", "installed-policy"} {
		t.Run(injury, func(t *testing.T) {
			e, store, boundary, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				_, err := continuationRPC(ctx, s, ac)
				if err == nil {
					return fmt.Errorf("unsafe original was accepted by continuation reader")
				}
				return err
			})
			if _, err := store.db.Exec(`CREATE TRIGGER continuation_unsafe_cut BEFORE UPDATE OF status ON attempts WHEN OLD.job_id='initial' AND OLD.step_id='task' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'fixture lost native completion'); END`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel, end := continuationOriginalEnd(t, t.Context())
			defer cancel()
			req.callerDeadline = end
			run, err := e.Run(ctx, req)
			if err == nil || run == nil {
				t.Fatal("missing original cut", err)
			}
			if _, err = store.db.Exec("DROP TRIGGER continuation_unsafe_cut"); err != nil {
				t.Fatal(err)
			}
			workers, err := e.Workers.List(ctx, run.ID)
			if err != nil || len(workers) != 1 || workers[0].Status != "closed" {
				t.Fatal(workers, err)
			}
			original := workers[0]
			messages, err := e.Workers.Messages(ctx, run.ID, original.ID)
			if err != nil || len(messages) != 1 {
				t.Fatal(messages, err)
			}
			wrapper := &continuationReopenInjuryBoundary{nativeContinuationBoundary: boundary}
			wrapper.injury = func(current context.Context, ac ActionContext) error {
				w := original
				switch injury {
				case "current-policy":
					e.Agents.(*nativeDependencyOccurrenceEngine).denied = true
					return nil
				case "installed-policy":
					store.nativePlanMu.Lock()
					store.nativePlanEngine = NativePlanVerifierFunc(func(context.Context, *NativePlanCapture, json.RawMessage, Run, Snapshot) error {
						return fmt.Errorf("fixture installed policy revoked")
					})
					store.nativePlanMu.Unlock()
					return nil
				case "exhausted":
					w.Remaining = 0
				case "uncertain":
					w.SkillTurnUncertain = true
				case "failure":
					w.FailureClass = "execution"
				case "session":
					w.SessionID = "foreign-session"
				case "definition":
					d := *w.Definition
					d.Bytes = "foreign definition"
					w.Definition = &d
				case "active":
					w.Status = RunStatusRunning
				case "pending-mailbox":
					message := messages[0]
					message.ID = "pending-continuation-message"
					message.RequestID = "pending-request"
					message.Sequence++
					message.Status = RunStatusQueued
					raw, _ := json.Marshal(message)
					_, err := store.db.ExecContext(current, "INSERT INTO messages VALUES(?,?,?,?,?,?)", message.ID, message.WorkerID, message.RequestID, message.Sequence, message.Status, raw)
					return err
				case "native-handle-closed":
					if _, err := store.db.ExecContext(current, "INSERT INTO native_handle_scopes VALUES(?,?,?)", "closed-fixture", run.ID, []byte(`{}`)); err != nil {
						return err
					}
					_, err := store.db.ExecContext(current, "INSERT INTO native_handle_workers VALUES(?,?)", w.ID, "closed-fixture")
					return err
				case "managed-hold":
					_, err := store.db.ExecContext(current, "INSERT INTO usage_observations VALUES(?,?,?)", messages[0].ID, managedSDKAttemptKey, []byte(`{"managed_sdk_attempt":{"state":"uncertain"}}`))
					return err
				case "tool-dispatched":
					_, err := store.db.ExecContext(current, "INSERT INTO tool_calls VALUES(?,?,?,?,?,?,?,?,?)", run.ID, ac.Generation, messages[0].ID, "pending-tool", "fixture", "work", "fingerprint", "dispatched", []byte(`{}`))
					return err
				case "invocation-unclean":
					_, err := store.db.ExecContext(current, "INSERT INTO invocations VALUES(?,?,?,?,?,?)", "unsettled-continuation", run.ID, ac.Generation, "running", []byte(`{}`), time.Now().UnixNano())
					return err
				case "finalizing":
					_, err := store.db.ExecContext(current, "UPDATE executions SET finalizing=1 WHERE run_id=? AND generation=?", run.ID, ac.Generation)
					return err
				case "foreign-admission":
					_, err := store.db.ExecContext(current, "UPDATE admission_requests SET request_id='foreign-request' WHERE run_id=?", run.ID)
					return err
				case "changed-original-end":
					_, snap, err := store.Load(current, run.ID)
					if err != nil {
						return err
					}
					copy := *snap.CallerDeadline
					copy.EndNS--
					snap.CallerDeadline = &copy
					raw, _ := json.Marshal(snap)
					_, err = store.db.ExecContext(current, "UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID)
					return err
				}
				return e.Workers.saveWorker(current, w)
			}
			e.Boundary = wrapper
			_, err = e.Resume(ctx, run.ID, nil, true)
			allowedCalls := 0
			if injury == "active" {
				allowedCalls = 1
			}
			if err == nil || !wrapper.injured || wrapper.injuryErr != nil || boundary.calls != allowedCalls {
				t.Fatal("unsafe original reached continuation", err, wrapper.injured, wrapper.injuryErr, boundary.calls)
			}
			var reopened int
			if err = store.db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE run_id=? AND type='agent.session_reopened'", run.ID).Scan(&reopened); err != nil || reopened != 0 {
				t.Fatal("unsafe original was reopened", reopened, err)
			}
			after, err := e.Workers.Messages(ctx, run.ID, original.ID)
			expected := 1
			if injury == "pending-mailbox" {
				expected = 2
			}
			if err != nil || len(after) != expected || actionHash(after[0]) != actionHash(messages[0]) {
				t.Fatal("unsafe recovery replayed original", after, err)
			}
		})
	}
}

func TestClosedNativeContinuationFinalTransactionFence(t *testing.T) {
	for _, injury := range []string{"worker", "message", "helper", "family-source", "owner", "admission", "finalizing", "original-end", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			checked := false
			e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				if checked {
					return nil
				}
				checked = true
				view, err := s.nativeContinuationView(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
				if err != nil {
					return err
				}
				selected, err := selectNativeContinuation(ctx, view)
				if err != nil {
					return err
				}
				baseline, err := s.readHelperNativeContinuation(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
				if err != nil {
					return err
				}
				manager := s.executor.Workers
				worker, err := manager.Get(ctx, view.current.RootRunID, baseline.Agent)
				if err != nil {
					return err
				}
				closed := worker
				closed.Status = "closed"
				if err = manager.saveWorker(ctx, closed); err != nil {
					return err
				}
				defer manager.saveWorker(context.WithoutCancel(ctx), worker)
				frame, err := s.store.nativeContinuationFrame(ctx, view, selected)
				if err != nil {
					return err
				}
				if _, err = s.projectNativeContinuationStatus(ctx, view, selected, frame, "closed"); err != nil {
					return err
				}
				called := false
				err = manager.reopenAgentTaskChecked(ctx, view.current.RootRunID, worker.ID, worker.Role, func(tx *sql.Tx) error {
					called = true
					var mutationErr error
					switch injury {
					case "worker":
						_, mutationErr = tx.ExecContext(ctx, "UPDATE workers SET record=json_set(record,'$.remaining_turns',3) WHERE id=?", worker.ID)
					case "message":
						_, mutationErr = tx.ExecContext(ctx, "UPDATE messages SET record=json_set(record,'$.prompt','changed') WHERE id=?", baseline.Original.InvocationID)
					case "helper":
						_, mutationErr = tx.ExecContext(ctx, "UPDATE action_attempts SET revision=revision+1 WHERE attempt_id=?", ac.AttemptID)
					case "family-source":
						_, mutationErr = tx.ExecContext(ctx, "UPDATE runs SET snapshot=json_set(snapshot,'$.inputs.plan','foreign') WHERE id=?", ac.RunID)
					case "owner":
						_, mutationErr = tx.ExecContext(ctx, "UPDATE runs SET owner='foreign' WHERE id=?", view.current.RuntimeOwner.RunID)
					case "admission":
						_, mutationErr = tx.ExecContext(ctx, "UPDATE admission_requests SET request_id='changed-request' WHERE run_id=?", view.current.RootRunID)
					case "finalizing":
						_, mutationErr = tx.ExecContext(ctx, "UPDATE executions SET finalizing=1 WHERE run_id=? AND generation=?", view.current.RuntimeOwner.RunID, view.current.RuntimeOwner.Generation)
					}
					if mutationErr != nil {
						return fmt.Errorf("fixture mutation: %w", mutationErr)
					}
					observed := ctx
					if injury == "original-end" {
						end := *originalCallerDeadline(ctx)
						end.EndNS--
						observed = context.WithValue(ctx, originalCallerDeadlineKey{}, &end)
					}
					if injury == "canceled" {
						var cancel context.CancelFunc
						observed, cancel = context.WithCancel(ctx)
						cancel()
					}
					err := s.checkClosedNativeContinuation(observed, tx, view, view, selected, frame, originalCallerDeadline(ctx))
					if err == nil {
						return fmt.Errorf("fixture accepted changed frame")
					}
					return fmt.Errorf("expected fenced refusal: %w", err)
				})
				if !called || err == nil || !strings.Contains(err.Error(), "expected fenced refusal:") {
					return fmt.Errorf("final fence did not refuse intended injury %s: %v", injury, err)
				}
				after, err := manager.Get(ctx, worker.RunID, worker.ID)
				if err != nil || actionHash(after) != actionHash(closed) {
					return fmt.Errorf("failed reopen changed original worker: %v", err)
				}
				var n int
				if err = s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE type='agent.session_reopened' AND run_id=?", worker.RunID).Scan(&n); err != nil || n != 0 {
					return fmt.Errorf("failed reopen committed an event: %d %v", n, err)
				}
				return nil
			})
			ctx, cancel, end := continuationOriginalEnd(t, t.Context())
			defer cancel()
			req.callerDeadline = end
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
				t.Fatal("real same-transaction fence control", run, err, checked)
			}
		})
	}
}

func TestClosedNativeContinuationNeedsActualPendingAdmission(t *testing.T) {
	for _, injury := range []string{"bindings-only", "canceled", "expired", "foreign-owner", "stale-generation", "missing-end"} {
		t.Run(injury, func(t *testing.T) {
			e, store, boundary, req := nativeContinuationFixture(t, func(context.Context, *taskStateService, ActionContext) error {
				return fmt.Errorf("preadmission test dispatched helper")
			})
			cut := &continuationBeforePrepareCut{nativeContinuationBoundary: boundary}
			e.Boundary = cut
			ctx, cancel, end := continuationOriginalEnd(t, t.Context())
			defer cancel()
			req.callerDeadline = end
			run, err := e.Run(ctx, req)
			if err == nil || run == nil {
				t.Fatal("missing committed-producer cut", err)
			}
			workers, err := e.Workers.List(ctx, run.ID)
			if err != nil || len(workers) != 1 {
				t.Fatal(workers, err)
			}
			original := workers[0]
			tested := false
			wrapper := &continuationReopenInjuryBoundary{nativeContinuationBoundary: boundary}
			wrapper.injury = func(current context.Context, ac ActionContext) error {
				_, snap, err := store.Load(current, ac.RunID)
				if err != nil {
					return err
				}
				run, _, err := store.Load(current, ac.RunID)
				if err != nil {
					return err
				}
				step := snap.Definitions[run.WorkflowRef].Jobs[ac.JobID].Steps[0]
				input, err := renderMap(step.Input, expressionContext{Inputs: snap.Inputs})
				if err != nil {
					return err
				}
				raw, _ := json.Marshal(input)
				observed := current
				switch injury {
				case "canceled":
					var stop context.CancelFunc
					observed, stop = context.WithCancel(current)
					stop()
				case "expired":
					var stop context.CancelFunc
					observed, stop = context.WithDeadline(current, time.Now().Add(-time.Second))
					defer stop()
				case "foreign-owner", "stale-generation":
					f := current.Value(fenceKey{}).(executionFence)
					if injury == "foreign-owner" {
						f.owner = "foreign"
					} else {
						f.generation++
					}
					observed = context.WithValue(current, fenceKey{}, f)
				case "missing-end":
					observed = context.WithValue(current, originalCallerDeadlineKey{}, (*CallerDeadline)(nil))
				}
				err = e.prepareClosedNativeContinuation(observed, step, ac, raw)
				if injury != "missing-end" && err == nil {
					return fmt.Errorf("nonadmitted helper prepared a session")
				}
				after, readErr := e.Workers.Get(current, original.RunID, original.ID)
				if readErr != nil || actionHash(after) != actionHash(original) {
					return fmt.Errorf("nonadmitted helper changed original session: %v", readErr)
				}
				tested = true
				return nil
			}
			// Stop after the bindings proof, before executeApplicationAction can admit
			// a helper. The test only observes the pending original, never dispatches it.
			e.Boundary = &continuationStopAfterInjury{wrapper}
			_, err = e.Resume(ctx, run.ID, nil, true)
			if err == nil || !tested || wrapper.injuryErr != nil || boundary.calls != 0 {
				t.Fatal("preadmission refusal control", err, tested, wrapper.injuryErr, boundary.calls)
			}
		})
	}
}

type continuationStopAfterInjury struct {
	*continuationReopenInjuryBoundary
}

func (b *continuationStopAfterInjury) RunContainerAction(ctx context.Context, req ContainerActionRequest) (ContainerActionResponse, error) {
	out, err := b.continuationReopenInjuryBoundary.RunContainerAction(ctx, req)
	if err == nil && b.injured && req.Context.JobID == "prepare" && req.Phase == "bindings" {
		return out, fmt.Errorf("fixture stops before durable helper admission")
	}
	return out, err
}
