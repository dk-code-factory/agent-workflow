package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

const priorFinalizerQuery = `{"operation":"get_current_prior_finalizer_v1"}`
const priorReaderStep = `    - id: dispose
      argv: [python3, /actions/helpers/action.py]
      protocol: action-v1
      effect: external_mutation
      caller-deadline: original-context-v1
      native-handles: inspect-prior-finalizer-v1
      finalizer-step: close
      input-schema: {type: object}
      output-schema: {type: object}
      input: {}
`

func TestPriorFinalizerReaderAuthenticatesOriginalCompletedScope(t *testing.T) {
	// Each hook phase is an independent read-only observation of its own
	// completed physical finalizer. No operational caller receives more time.
	for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
		t.Run(phase, func(t *testing.T) {
			started := time.Now()
			closed, observed := false, false
			e, store, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				invocation := &helperInvocation{helperCoordinate(ac), "execute"}
				if ac.StepID == "close" {
					proof, err := s.nativeHandles(ctx, invocation, true)
					closed = err == nil && proof.Finalized
					return err
				}
				if ac.StepID != "dispose" || !closed {
					return fmt.Errorf("reader before actual finalizer")
				}
				var eventsBefore int
				if err := s.store.db.QueryRow("SELECT count(*) FROM events").Scan(&eventsBefore); err != nil {
					return err
				}
				d, revoke, err := s.capability(ctx, phase, ac)
				if err != nil {
					return err
				}
				readStarted := time.Now()
				code, raw := taskStateRPC(t, s, d.Token, priorFinalizerQuery)
				t.Logf("prior finalizer phase=%s read=%s total=%s HTTP=%d", phase, time.Since(readStarted), time.Since(started), code)
				revoke()
				var got HelperPriorFinalizerEvidence
				if code != http.StatusOK || json.Unmarshal(raw, &got) != nil {
					return fmt.Errorf("prior reader %s: %d %s", phase, code, raw)
				}
				if got.Version != 1 || got.Kind != "helper-prior-finalizer-v1" || got.ExecutionAuthority != "none" || got.CurrentRun.OriginalAction.StepID != "dispose" || got.FinalizerAction.StepID != "close" || got.FinalizerAction.RunID != ac.RunID || got.FinalizerAction.JobID != ac.JobID || got.FinalizerAction.Iteration != ac.Iteration || got.NativeHandles.CurrentRun.OriginalAction != got.FinalizerAction || got.NativeHandles.CurrentRun.RuntimeOwner != got.CurrentRun.RuntimeOwner || !got.NativeHandles.Finalized || len(got.NativeHandles.Handles) != 3 {
					return fmt.Errorf("wrong original-finalizer association: %+v", got)
				}
				for _, handle := range got.NativeHandles.Handles {
					if !handle.Closed {
						return fmt.Errorf("unclosed original handle")
					}
					if _, err = s.executor.Workers.sendTask(ctx, got.CurrentRun.RootRunID, handle.Agent, "forbidden-prior-reader-message", AgentRequest{Prompt: "forbidden"}); err == nil {
						return fmt.Errorf("finalized worker admitted a writer after prior read")
					}
				}
				var eventsAfter int
				if err := s.store.db.QueryRow("SELECT count(*) FROM events").Scan(&eventsAfter); err != nil {
					return err
				}
				if eventsBefore != eventsAfter {
					return fmt.Errorf("read mutated lifecycle")
				}
				observed = true
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			t.Logf("prior finalizer phase=%s completed total=%s", phase, time.Since(started))
			if err != nil || run.Status != RunStatusSucceeded || !closed || !observed {
				t.Fatal(run, closed, observed, err)
			}
			var scopes int
			if err = store.db.QueryRow("SELECT count(*) FROM native_handle_scopes").Scan(&scopes); err != nil || scopes != 1 {
				t.Fatal("reader changed original close scope", scopes, err)
			}
		})
	}
}

func TestPriorFinalizerReaderRejectsChangedDeclarations(t *testing.T) {
	for _, injury := range []string{"missing-prior", "self", "later", "other-job", "dynamic", "missing-close-privilege", "close-selector", "ordinary", "no-deadline"} {
		t.Run(injury, func(t *testing.T) {
			source := nativeHandleRoot + priorReaderStep
			switch injury {
			case "missing-prior":
				source = strings.Replace(source, "finalizer-step: close", "finalizer-step: missing", 1)
			case "self":
				source = strings.Replace(source, "finalizer-step: close", "finalizer-step: dispose", 1)
			case "later":
				source = strings.Replace(source, priorReaderStep, "PENDING-READER", 1)
				source = strings.Replace(source, "    - id: close", priorReaderStep+"    - id: close", 1)
				source = strings.Replace(source, "PENDING-READER", "", 1)
			case "other-job":
				source = strings.Replace(source, "finalizer-step: close", "finalizer-step: unrelated.other", 1)
			case "dynamic":
				source = strings.Replace(source, "finalizer-step: close", "finalizer-step: '${{ inputs.selected }}'", 1)
			case "missing-close-privilege":
				source = strings.Replace(source, "native-handles: close-direct-needs-v1", "native-handles: inspect-prior-finalizer-v1", 1)
			case "close-selector":
				source = strings.Replace(source, "native-handles: close-direct-needs-v1", "native-handles: close-direct-needs-v1\n      finalizer-step: dispose", 1)
			case "ordinary":
				source = strings.Replace(source, "native-handles: inspect-prior-finalizer-v1", "native-handles: ''", 1)
			case "no-deadline":
				index := strings.LastIndex(source, "caller-deadline: original-context-v1")
				source = source[:index] + strings.Replace(source[index:], "caller-deadline: original-context-v1", "caller-deadline: ''", 1)
			}
			w, err := Parse([]byte(source))
			if err != nil {
				t.Fatal("fixture source", err)
			}
			rejected := false
			for job, j := range w.Jobs {
				for _, step := range j.Steps {
					if err = validateContainerProtocolWith(w, job, step, func(*Workflow, any) error { return nil }); err != nil {
						rejected = true
					}
				}
			}
			if !rejected {
				t.Fatal("invalid prior declaration admitted", injury)
			}
		})
	}
}

func TestPriorFinalizerReaderRejectsChangedHistoricalAuthority(t *testing.T) {
	for _, injury := range []string{"selectors", "other-job", "other-root", "iteration", "stale-owner", "scope-fence", "worker-fence", "active-writer", "uncertain-message", "incomplete-finalizer", "latest-incomplete", "status-column", "contract", "cancel", "source", "current-policy", "owner-during"} {
		t.Run(injury, func(t *testing.T) {
			rejected := false
			e, _, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				if ac.StepID == "close" {
					_, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, true)
					return err
				}
				invocation := &helperInvocation{helperCoordinate(ac), "execute"}
				baseline, err := s.readHelperPriorFinalizer(ctx, invocation)
				if err != nil {
					return err
				}
				if len(baseline.NativeHandles.Handles) == 0 {
					return fmt.Errorf("no actual prior handles")
				}
				switch injury {
				case "selectors":
					d, revoke, err := s.capability(ctx, "execute", ac)
					if err != nil {
						return err
					}
					defer revoke()
					for _, query := range []string{
						`{"operation":"get_current_prior_finalizer_v1","finalizer_step":"close"}`,
						`{"operation":"get_current_prior_finalizer_v1","root":"foreign"}`,
						`{"operation":"get_current_prior_finalizer_v1","handle":"foreign"}`,
						`{"operation":"get_current_prior_finalizer_v1","operation":"get_current_prior_finalizer_v1"}`,
					} {
						if code, raw := taskStateRPC(t, s, d.Token, query); code != http.StatusBadRequest {
							return fmt.Errorf("selector accepted: %d %s", code, raw)
						}
					}
					if _, err = s.nativeHandles(ctx, invocation, true); err == nil {
						return fmt.Errorf("reader acquired second close privilege")
					}
					rejected = true
					return nil
				case "other-job":
					invocation.action.JobID = "analysis"
				case "other-root":
					invocation.action.RunID = baseline.NativeHandles.Handles[0].RunID
				case "iteration":
					invocation.action.Iteration++
				case "stale-owner":
					_, err = s.store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID)
				case "scope-fence":
					_, err = s.store.db.Exec("DELETE FROM native_handle_scopes WHERE id=?", baseline.NativeHandles.ScopeDigest)
				case "worker-fence":
					_, err = s.store.db.Exec("DELETE FROM native_handle_workers WHERE worker_id=?", baseline.NativeHandles.Handles[0].Agent)
				case "active-writer":
					id := baseline.NativeHandles.Handles[0].Agent
					s.executor.Workers.mu.Lock()
					s.executor.Workers.active[id] = func() {}
					s.executor.Workers.mu.Unlock()
					defer func() {
						s.executor.Workers.mu.Lock()
						delete(s.executor.Workers.active, id)
						s.executor.Workers.mu.Unlock()
					}()
				case "uncertain-message":
					_, err = s.store.db.Exec("UPDATE messages SET status='running',record=json_set(CAST(record AS TEXT),'$.status','running') WHERE id=?", baseline.NativeHandles.Handles[0].Messages[0].MessageID)
				case "incomplete-finalizer":
					_, err = s.store.db.Exec("UPDATE action_attempts SET record=json_set(CAST(record AS TEXT),'$.state','admitted') WHERE attempt_id=?", baseline.FinalizerAction.AttemptID)
				case "latest-incomplete":
					var attempts []ActionAttempt
					attempts, err = s.store.ActionAttempts(ctx, ac.RunID)
					if err == nil {
						for _, prior := range attempts {
							if prior.Attempt.ID != baseline.FinalizerAction.AttemptID {
								continue
							}
							prior.Attempt.ID, prior.Attempt.Status = randomID(), RunStatusRunning
							prior.Attempt.Number++
							prior.Context.AttemptID, prior.Context.Attempt = prior.Attempt.ID, prior.Attempt.Number
							prior.State, prior.Revision = "admitted", 1
							err = s.store.AdmitAction(ctx, prior)
							break
						}
					}
				case "status-column":
					_, err = s.store.db.Exec("UPDATE attempts SET status='running' WHERE id=?", baseline.FinalizerAction.AttemptID)
				case "contract":
					_, err = s.store.db.Exec("UPDATE action_attempts SET record=json_set(CAST(record AS TEXT),'$.contract.implementation','foreign') WHERE attempt_id=?", baseline.FinalizerAction.AttemptID)
				case "current-policy", "owner-during":
					current := &helperSourceCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine), deny: injury == "current-policy"}
					if injury == "owner-during" {
						current.during = func() error {
							_, err := s.store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID)
							return err
						}
					}
					s.executor.Agents = current
				case "cancel":
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				case "source":
					_, snap, loadErr := s.store.Load(ctx, ac.RunID)
					if loadErr != nil {
						return loadErr
					}
					dir, pathErr := s.store.AssetBundlePath(snap.NativePlan.Source)
					if pathErr != nil {
						return pathErr
					}
					name := filepath.Join(dir, "workflows/main.yml")
					if err = os.Chmod(name, 0600); err == nil {
						err = os.WriteFile(name, []byte("foreign source"), 0600)
					}
				}
				if err != nil {
					return err
				}
				value, err := s.readHelperPriorFinalizer(ctx, invocation)
				rejected = err != nil && value == nil
				if !rejected {
					return fmt.Errorf("changed historical authority accepted: %s", injury)
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, _ = e.Run(ctx, req) // Some injuries deliberately invalidate subsequent engine saves.
			if !rejected {
				t.Fatal("injury did not reach expected refusal", injury)
			}
		})
	}
}

func TestPriorFinalizerReaderReauditsRecoveredRuntimeCleanup(t *testing.T) {
	started := time.Now()
	// This test owns owner-change/runtime cleanup semantics, using one real
	// nested reusable assessment. The repeated three-handle/six-message scope
	// remains covered by TestNativeHandleFinalizerOwnsAllRepeatedPhysicalSessionsAndContinuations.
	oneAssessment := strings.Replace(nativeHandleOuter, "max-attempts: 3", "max-attempts: 1", 1)
	oneAssessment = strings.Replace(oneAssessment, "iteration.number == 3", "iteration.number == 1", 1)
	var original ActionContext
	e, store, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if ac.StepID == "close" {
			_, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, true)
			return err
		}
		original = ac
		_, err := s.readHelperPriorFinalizer(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
		return err
	}, nativeHandleStage, oneAssessment)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	t.Logf("prior finalizer recovery phase=initial-run total=%s", time.Since(started))
	if err != nil || original.AttemptID == "" {
		t.Fatal(run, err)
	}
	run.Status = RunStatusInterrupted
	if err = store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(ctx, run.ID, "prior-reader-recovery", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = RunStatusRunning
	if err = store.Claim(ctx, resumed, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx = fenceContext(ctx, resumed)
	fresh, err := OpenSQLite(store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	fresh.configureNativePlanVerifier(store.currentNativePlanVerifier())
	manager := &WorkerManager{Store: fresh, Factory: e.Workers.Factory, Slots: e.Slots}
	if err = manager.Init(ctx); err != nil {
		t.Fatal(err)
	}
	copy := *e
	copy.Store, copy.Workers = fresh, manager
	s, err := copy.newTaskStateService(ctx)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	defer s.close()
	invocation := &helperInvocation{helperCoordinate(original), "reconcile"}
	readStarted := time.Now()
	read, err := s.readHelperPriorFinalizer(ctx, invocation)
	t.Logf("prior finalizer recovery phase=first-recovered-read read=%s total=%s", time.Since(readStarted), time.Since(started))
	if err != nil || !read.NativeHandles.Finalized || read.CurrentRun.RuntimeOwner.Generation <= original.Generation || read.FinalizerAction.Generation != original.Generation {
		t.Fatal(read, err)
	}
	// Durable closed worker rows do not prove cleanup after a process/owner change.
	cleanup := runtimeexec.Record{ID: randomID(), RunID: run.ID, Generation: resumed.Generation, Owner: resumed.Owner, LogicalID: read.NativeHandles.Handles[0].Messages[0].MessageID, Kind: "worker", State: "running"}
	if err = fresh.AdmitInvocation(ctx, cleanup); err != nil {
		t.Fatal(err)
	}
	readStarted = time.Now()
	if got, err := s.readHelperPriorFinalizer(ctx, invocation); err == nil || got != nil {
		t.Fatal("restored closed status hid active runtime", got, err)
	}
	t.Logf("prior finalizer recovery phase=active-runtime-refusal read=%s total=%s", time.Since(readStarted), time.Since(started))
	cleanup.State = "cleaned"
	if err = fresh.UpdateInvocation(ctx, cleanup); err != nil {
		t.Fatal(err)
	}
	readStarted = time.Now()
	got, err := s.readHelperPriorFinalizer(ctx, invocation)
	t.Logf("prior finalizer recovery phase=cleaned-runtime-read read=%s total=%s", time.Since(readStarted), time.Since(started))
	if err != nil || got.NativeHandles.ScopeDigest != read.NativeHandles.ScopeDigest || got.FinalizerAction != read.FinalizerAction {
		t.Fatal(got, err)
	}
	if _, err = fresh.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID); err != nil {
		t.Fatal(err)
	}
	readStarted = time.Now()
	if got, err = s.readHelperPriorFinalizer(ctx, invocation); err == nil || got != nil {
		t.Fatal("stale recovered owner retained read authority", got, err)
	}
	t.Logf("prior finalizer recovery phase=stale-owner-refusal read=%s total=%s", time.Since(readStarted), time.Since(started))
}
