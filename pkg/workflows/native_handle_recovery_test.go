package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func closeCompletedNativeHandleFixture(ctx context.Context, s *taskStateService, root string, handle HelperNativeHandle) error {
	for _, message := range handle.Messages {
		if !message.Terminal || !message.CleanupConfirmed {
			return fmt.Errorf("fixture must close an already completed original writer")
		}
	}
	manager := s.executor.Workers
	if err := manager.Interrupt(ctx, root, handle.Agent, true); err != nil {
		return err
	}
	manager.mu.Lock()
	done := manager.done[handle.Agent]
	manager.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestNativeHandleFinalizerAcceptsAlreadyClosedTerminalWorker(t *testing.T) {
	checked := false
	e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		current, err := s.store.currentHelperRun(ctx, invocation)
		if err != nil {
			return err
		}
		audit, err := s.store.auditNativeHandles(ctx, current, s.executor.nativePlan.Capture)
		if err != nil {
			return err
		}
		if err = closeCompletedNativeHandleFixture(ctx, s, current.RootRunID, audit.evidence.Handles[0]); err != nil {
			return err
		}
		out, err := s.nativeHandles(ctx, invocation, true)
		if err != nil || out == nil || !out.Finalized {
			return fmt.Errorf("closed terminal original worker was refused: %v", err)
		}
		checked = true
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if run, err := e.Run(ctx, req); err != nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, checked, err)
	}
}

func TestNativeHandleFinalizerRejectsUnenumeratedAndUncertainHistory(t *testing.T) {
	for _, injury := range []string{"queued", "running", "uncertain", "outside-message", "outside-worker", "child-worker", "attempt-runtime", "stale", "cancel", "no-deadline"} {
		t.Run(injury, func(t *testing.T) {
			checked := false
			e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				invocation := &helperInvocation{helperCoordinate(ac), "execute"}
				current, err := s.store.currentHelperRun(ctx, invocation)
				if err != nil {
					return err
				}
				audit, err := s.store.auditNativeHandles(ctx, current, s.executor.nativePlan.Capture)
				if err != nil {
					return err
				}
				handle := audit.evidence.Handles[0]
				id := handle.Messages[0].MessageID
				if injury == "queued" {
					// A live idle worker can consume this injected queued row while
					// finalization audits it. Close/join only its completed original
					// writer first, so this remains uncertain retained history.
					if err = closeCompletedNativeHandleFixture(ctx, s, current.RootRunID, handle); err != nil {
						return err
					}
				}
				switch injury {
				case "queued", "running", "uncertain", "outside-message":
					var raw []byte
					var message WorkerMessage
					if err = s.store.db.QueryRow("SELECT record FROM messages WHERE id=?", id).Scan(&raw); err != nil {
						return err
					}
					if err = decodeJSONWithNumbers(raw, &message); err != nil {
						return err
					}
					switch injury {
					case "queued", "running":
						message.Status = injury
					case "uncertain":
						message.UnsafeFailureClass = "cleanup"
					case "outside-message":
						message.TaskAttemptID = "foreign-original-attempt"
					}
					raw, _ = json.Marshal(message)
					_, err = s.store.db.Exec("UPDATE messages SET status=?,record=? WHERE id=?", message.Status, raw, id)
				case "outside-worker":
					attempts, readErr := s.store.Attempts(ctx, current.RootRunID)
					if readErr != nil {
						return readErr
					}
					for _, attempt := range attempts {
						if attempt.JobID == "unrelated" {
							attempt.AgentTask.Reference = handle.Agent
							raw, _ := json.Marshal(attempt)
							_, err = s.store.db.Exec("UPDATE attempts SET record=? WHERE id=?", raw, attempt.ID)
						}
					}
				case "child-worker":
					worker := audit.workers[handle.Agent]
					worker.ID = randomID()
					worker.ParentID = handle.Agent
					raw, _ := json.Marshal(worker)
					_, err = s.store.db.Exec("INSERT INTO workers VALUES(?,?,?,?,?,?)", worker.ID, worker.RunID, worker.ParentID, worker.Role, worker.Status, raw)
				case "attempt-runtime":
					f := ctx.Value(fenceKey{}).(executionFence)
					err = s.store.AdmitInvocation(ctx, runtimeexec.Record{ID: randomID(), RunID: current.RootRunID, Generation: f.generation, Owner: f.owner, LogicalID: handle.AttemptID, Kind: "fixture-original-attempt", State: "running"})
				case "stale":
					_, err = s.store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", current.RootRunID)
				case "cancel":
					_, err = s.store.db.Exec("INSERT INTO cancellations VALUES(?,0)", current.RootRunID)
				case "no-deadline":
					ctx = context.WithoutCancel(ctx)
				}
				if err != nil {
					return err
				}
				if out, err := s.nativeHandles(ctx, invocation, true); err == nil || out != nil {
					return fmt.Errorf("uncertain/foreign handle received successful closure: %s", injury)
				} else if injury == "queued" && !strings.Contains(err.Error(), "native assessment messages or cleanup remain uncertain") {
					return fmt.Errorf("queued history missed its uncertainty guard: %w", err)
				}
				if injury == "queued" {
					var status string
					if err = s.store.db.QueryRowContext(ctx, "SELECT status FROM messages WHERE id=?", id).Scan(&status); err != nil {
						return err
					}
					worker, err := s.executor.Workers.Get(ctx, current.RootRunID, handle.Agent)
					if err != nil || worker.Status != "closed" || status != "queued" {
						return fmt.Errorf("queued original history was consumed: worker=%s message=%s err=%v", worker.Status, status, err)
					}
				}
				checked = true
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, runErr := e.Run(ctx, req)
			if !checked {
				t.Fatalf("required injury never reached the authenticated finalizer: run=%+v err=%v", run, runErr)
			}
		})
	}
}

func TestNativeHandleFinalizerJoinsSelectedWritersWithinCallerEnd(t *testing.T) {
	checked := false
	e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		current, err := s.store.currentHelperRun(ctx, invocation)
		if err != nil {
			return err
		}
		audit, err := s.store.auditNativeHandles(ctx, current, s.executor.nativePlan.Capture)
		if err != nil {
			return err
		}
		id := audit.evidence.Handles[0].Agent
		m := s.executor.Workers
		canceled, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		m.mu.Lock()
		m.active[id] = func() {
			select {
			case <-canceled:
			default:
				close(canceled)
			}
		}
		m.activeRuns[id] = current.RootRunID
		m.done[id] = done
		m.mu.Unlock()
		go func() {
			<-release
			m.mu.Lock()
			delete(m.active, id)
			delete(m.activeRuns, id)
			close(done)
			delete(m.done, id)
			m.mu.Unlock()
		}()
		result := make(chan error, 1)
		go func() {
			out, err := s.nativeHandles(ctx, invocation, true)
			if err == nil && (out == nil || !out.Finalized) {
				err = fmt.Errorf("missing final closure")
			}
			result <- err
		}()
		select {
		case <-canceled:
		case <-ctx.Done():
			close(release)
			return ctx.Err()
		}
		select {
		case err := <-result:
			close(release)
			return fmt.Errorf("manager cancellation substituted for joining: %v", err)
		default:
		}
		close(release)
		if err = <-result; err != nil {
			return err
		}
		checked = true
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if run, err := e.Run(ctx, req); err != nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, checked, err)
	}
}

func TestNativeHandleDeclarationCannotBeAddedByInputsOrReadOnlyEffects(t *testing.T) {
	for _, source := range []string{
		strings.Replace(nativeHandleRoot, "close-direct-needs-v1", "arbitrary-workers-v1", 1),
		strings.Replace(nativeHandleRoot, "effect: external_mutation", "effect: read_only", 1),
		strings.Replace(nativeHandleRoot, "caller-deadline: original-context-v1", "", 1),
		strings.Replace(nativeHandleRoot, "needs: [analysis]", "needs: []", 1),
		strings.Replace(nativeHandleRoot, "protocol: action-v1", "protocol: ''", 1),
	} {
		w, err := Parse([]byte(source))
		if err == nil && Validate(w) == nil {
			t.Fatal("invalid captured close authority admitted")
		}
	}
}

func TestNativeHandleJoinDeadlineDoesNotGrantCleanupTime(t *testing.T) {
	checked := false
	e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		current, err := s.store.currentHelperRun(ctx, invocation)
		if err != nil {
			return err
		}
		audit, err := s.store.auditNativeHandles(ctx, current, s.executor.nativePlan.Capture)
		if err != nil {
			return err
		}
		id := audit.evidence.Handles[0].Agent
		m := s.executor.Workers
		done := make(chan struct{})
		canceled := false
		m.mu.Lock()
		m.active[id] = func() { canceled = true }
		m.activeRuns[id] = current.RootRunID
		m.done[id] = done
		m.mu.Unlock()
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		start := time.Now()
		err = m.closeNativeHandleScope(short, audit)
		cancel()
		m.mu.Lock()
		delete(m.active, id)
		delete(m.activeRuns, id)
		close(done)
		delete(m.done, id)
		m.mu.Unlock()
		if !canceled || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
			return fmt.Errorf("join ignored existing end: %v", err)
		}
		out, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"}, true)
		if err != nil || !out.Finalized {
			return fmt.Errorf("durable interrupted close failed reconciliation: %v", err)
		}
		checked = true
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if run, err := e.Run(ctx, req); err != nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, checked, err)
	}
}

func TestNativeHandleFinalizationPreservesOrdinaryFailedPartialResults(t *testing.T) {
	checked := false
	stage := strings.Replace(nativeHandleStage, "- id: first", "- id: first\n      continue-on-error: true", 1)
	e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		out, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, true)
		if err != nil {
			return err
		}
		failed := 0
		for _, handle := range out.Handles {
			for _, message := range handle.Messages {
				if message.Status == RunStatusFailed {
					failed++
					var raw []byte
					var retained WorkerMessage
					if err = s.store.db.QueryRow("SELECT record FROM messages WHERE id=?", message.MessageID).Scan(&raw); err != nil {
						return err
					}
					if err = decodeJSONWithNumbers(raw, &retained); err != nil {
						return err
					}
					if !message.Terminal || !message.CleanupConfirmed || retained.Result.Outputs["text"] != "historical partial assessment" || retained.Error == "" || actionHash(retained.Result) != message.ResultSHA256 {
						return fmt.Errorf("partial failed outcome rewritten")
					}
				}
			}
		}
		if !out.Finalized || failed != 1 {
			return fmt.Errorf("failed historical handle omitted")
		}
		checked = true
		return nil
	}, stage)
	engine := e.Agents.(*envelopeExecutionEngine)
	respond := engine.target.respond
	once := false
	engine.target.respond = func(request SessionRequest) (map[string]any, error) {
		if !once && strings.Contains(request.Prompt, "Inspect") {
			once = true
			return map[string]any{"text": "historical partial assessment"}, fmt.Errorf("%w: scripted ordinary rejection", ErrProviderFailure)
		}
		return respond(request)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if run, err := e.Run(ctx, req); err != nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, checked, err)
	}
}
