package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// This reference is the original six-proof body, retained ONLY as a test oracle.
// It runs the same actual admitted/native journals and manager, not fabricated
// metadata. No old reference is reachable from a production operation.
func (s *taskStateService) priorFinalizerSixProofReference(ctx context.Context, invocation *helperInvocation) (*HelperPriorFinalizerEvidence, error) {
	current, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if s.executor == nil || s.executor.Workers == nil || current.OriginalAction.RunID != current.RootRunID {
		return nil, fmt.Errorf("prior finalizer requires original root helper")
	}
	view := &verifiedNativePlanRead{id: current.RootRunID}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	if bound == nil || bound.ExpectedIdentity != current.NativePlanIdentity || view.run == nil || view.run.ID != current.RootRunID || view.run.OriginID != view.run.ID || view.run.WorkflowRef != current.OriginalAction.Workflow {
		return nil, fmt.Errorf("prior finalizer original root differs")
	}
	raw, ok := bound.Capture.ReadFile(bound.Entry)
	if !ok || bound.Entry != view.run.WorkflowRef {
		return nil, fmt.Errorf("prior finalizer root source unavailable")
	}
	w, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	job, ok := w.Jobs[current.OriginalAction.JobID]
	if !ok {
		return nil, fmt.Errorf("prior finalizer job missing")
	}
	var declaration *Step
	for i := range job.Steps {
		step := &job.Steps[i]
		if stepID(*step, i) == current.OriginalAction.StepID {
			if declaration != nil {
				return nil, fmt.Errorf("ambiguous prior reader")
			}
			declaration = step
		}
	}
	if declaration == nil || declaration.NativeHandles != inspectPriorFinalizerV1 || declaration.Protocol != ContainerActionV1 || validateNativeHandleStep(w, current.OriginalAction.JobID, *declaration) != nil {
		return nil, fmt.Errorf("prior finalizer reader is not source-declared")
	}
	// Running jobs publish their aggregate Steps only after the whole job
	// finishes. The physical journal is authoritative between its two steps.
	var attemptID, attemptStatus string
	var attemptRaw, actionRaw []byte
	var revision int
	if err = s.store.db.QueryRowContext(ctx, priorFinalizerJournalSQL, maxNativeHandleReadBytes, maxNativeHandleReadBytes, current.RootRunID, current.OriginalAction.JobID, declaration.FinalizerStep, current.OriginalAction.Iteration).Scan(&attemptID, &attemptStatus, &attemptRaw, &actionRaw, &revision); err != nil {
		return nil, err
	}
	if len(attemptRaw) == 0 || len(actionRaw) == 0 || len(attemptRaw)+len(actionRaw) > maxNativeHandleReadBytes || attemptStatus != RunStatusSucceeded {
		return nil, fmt.Errorf("prior finalizer journal exceeds bound")
	}
	var attempt Attempt
	var original ActionAttempt
	if decodeJSONWithNumbers(attemptRaw, &attempt) != nil || decodeJSONWithNumbers(actionRaw, &original) != nil || !JSONValuesEqual(attempt, original.Attempt) || original.Revision != revision || original.State != "completed" || attempt.ID != attemptID || attempt.RunID != current.RootRunID || attempt.JobID != current.OriginalAction.JobID || attempt.StepID != declaration.FinalizerStep || attempt.Iteration != current.OriginalAction.Iteration || attempt.Status != RunStatusSucceeded || original.Context.RunID != attempt.RunID || original.Context.JobID != attempt.JobID || original.Context.StepID != attempt.StepID || original.Context.Iteration != attempt.Iteration || original.Context.AttemptID != attempt.ID || original.Context.Attempt != attempt.Number || original.Context.Generation < 1 || original.Context.Generation > current.RuntimeOwner.Generation || original.Contract.Name != containerActionName(bound.Entry, attempt.JobID, attempt.StepID) || !JSONValuesEqual(original.Contract, view.snapshot.ActionContracts[containerActionName(bound.Entry, attempt.JobID, attempt.StepID)]) || original.InputFingerprint != actionHash(original.Input) || original.BindingsFingerprint != actionHash(original.Bindings) {
		return nil, fmt.Errorf("prior finalizer completed action journal differs")
	}
	coordinate := helperCoordinate(original.Context)
	coordinate.Workflow = bound.Entry
	// nativeHandles(false) independently restores the historical source scope,
	// checks all actual messages/workers and durable fences, and joins no runtime.
	historical := &helperInvocation{action: helperCoordinate(original.Context), phase: invocation.phase}
	handles, err := s.nativeHandles(ctx, historical, false)
	if err != nil {
		return nil, err
	}
	if handles == nil || !handles.Finalized || handles.CurrentRun.OriginalAction != coordinate || handles.CurrentRun.RuntimeOwner != current.RuntimeOwner || handles.CaptureIdentity != bound.Capture.Identity() {
		return nil, fmt.Errorf("prior finalizer is not freshly closed and joined")
	}
	after, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *after != *current {
		return nil, fmt.Errorf("prior finalizer reader owner changed")
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	var finalAttempt, finalAction []byte
	var finalRevision int
	var finalID, finalStatus string
	if err = tx.QueryRowContext(ctx, priorFinalizerJournalSQL, maxNativeHandleReadBytes, maxNativeHandleReadBytes, current.RootRunID, current.OriginalAction.JobID, declaration.FinalizerStep, current.OriginalAction.Iteration).Scan(&finalID, &finalStatus, &finalAttempt, &finalAction, &finalRevision); err != nil {
		return nil, err
	}
	if finalID != attemptID || finalStatus != attemptStatus || !bytes.Equal(attemptRaw, finalAttempt) || !bytes.Equal(actionRaw, finalAction) || revision != finalRevision {
		return nil, fmt.Errorf("prior finalizer journal changed during observation")
	}
	return &HelperPriorFinalizerEvidence{Version: 1, Kind: "helper-prior-finalizer-v1", ExecutionAuthority: "none", CurrentRun: current, FinalizerAction: coordinate, NativeHandles: handles}, ctx.Err()
}

func TestPriorFinalizerRequestProofCountsAndWire(t *testing.T) {
	checked := false
	e, _, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		if ac.StepID == "close" {
			_, err := s.nativeHandles(ctx, invocation, true)
			return err
		}
		installed := &helperIdentityCountingVerifier{NativePlanVerifier: s.store.currentNativePlanVerifier()}
		s.store.nativePlanMu.Lock()
		s.store.nativePlanEngine = installed
		s.store.nativePlanMu.Unlock()
		current := &helperSourceCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine)}
		s.executor.Agents = current
		var members int
		if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM runs WHERE id=? OR origin_id=?", ac.RunID, ac.RunID).Scan(&members); err != nil {
			return err
		}
		if members < 2 {
			return fmt.Errorf("counter fixture must include genuine reusable descendants")
		}
		var events int
		if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM events").Scan(&events); err != nil {
			return err
		}
		reference, err := s.priorFinalizerSixProofReference(ctx, invocation)
		if err != nil {
			return err
		}
		if installed.calls != 6*members || current.calls != 2*members {
			return fmt.Errorf("old proof counts installed=%d current=%d members=%d", installed.calls, current.calls, members)
		}
		baseline, err := json.Marshal(reference)
		if err != nil {
			return err
		}
		for _, phase := range []string{"execute", "bindings", "validate_checkpoint", "reconcile"} {
			invocation.phase = phase
			beforeInstalled, beforeCurrent := installed.calls, current.calls
			descriptor, revoke, err := s.capability(ctx, phase, ac)
			if err != nil {
				return err
			}
			code, raw := taskStateRPC(t, s, descriptor.Token, priorFinalizerQuery)
			revoke()
			if code != http.StatusOK {
				return fmt.Errorf("actual RPC %s: %d %s", phase, code, raw)
			}
			var got HelperPriorFinalizerEvidence
			if err := json.Unmarshal(raw, &got); err != nil {
				return err
			}
			if installed.calls-beforeInstalled != 2*members || current.calls-beforeCurrent != 2*members {
				return fmt.Errorf("new proof counts installed=%d current=%d members=%d", installed.calls-beforeInstalled, current.calls-beforeCurrent, members)
			}
			// The only intended phase difference is the authenticated hook phase.
			got.CurrentRun.Phase, got.NativeHandles.CurrentRun.Phase = "execute", "execute"
			actual, err := json.Marshal(got)
			if err != nil {
				return err
			}
			if !bytes.Equal(actual, baseline) {
				return fmt.Errorf("six/two-proof wire differs")
			}
		}
		var after int
		if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM events").Scan(&after); err != nil {
			return err
		}
		if after != events {
			return fmt.Errorf("read changed native lifecycle")
		}
		t.Logf("physical members=%d; original installed proof callbacks=%d; new callbacks per independent RPC=%d; current-executor callbacks unchanged=%d", members, 6*members, 2*members, 2*members)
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

const priorProofSingleAssessment = "on: {workflow_call: {}}\njobs:\n  stages:\n    uses: workflows/stage.yml\n"

type priorProofInjuryVerifier struct {
	NativePlanVerifier
	calls, at int
	injury    func(context.Context) error
}

func (v *priorProofInjuryVerifier) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	v.calls++
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	if v.calls == v.at {
		return v.injury(ctx)
	}
	return nil
}

func TestPriorFinalizerRequestProofFinalFenceInjuries(t *testing.T) {
	for _, injury := range []string{"member-bytes", "message-bytes", "worker-bytes", "finalizer-revision", "finalizer-successor", "cancel", "owner", "admission", "finalizing", "runtime", "tool", "managed-hold", "active-manager", "current-policy", "installed-policy", "external-cancel"} {
		t.Run(injury, func(t *testing.T) {
			rejected, injured := false, false
			var mutationErr error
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
				var members int
				if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM runs WHERE id=? OR origin_id=?", ac.RunID, ac.RunID).Scan(&members); err != nil {
					return err
				}
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				handle := baseline.NativeHandles.Handles[0]
				currentEngine := &helperSourceCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine)}
				s.executor.Agents = currentEngine
				verifier := &priorProofInjuryVerifier{NativePlanVerifier: s.store.currentNativePlanVerifier(), at: 2 * members}
				if injury == "current-policy" || injury == "installed-policy" {
					verifier.at = members + 1
				}
				verifier.injury = func(_ context.Context) error {
					injured = true
					var err error
					switch injury {
					case "member-bytes":
						_, err = s.store.db.Exec("UPDATE runs SET record=json_set(CAST(record AS TEXT),'$.error','same physical identity mutation') WHERE id=?", handle.RunID)
					case "message-bytes":
						_, err = s.store.db.Exec("UPDATE messages SET record=json_set(CAST(record AS TEXT),'$.result.output','changed') WHERE id=?", handle.Messages[0].MessageID)
					case "worker-bytes":
						_, err = s.store.db.Exec("UPDATE workers SET record=json_set(CAST(record AS TEXT),'$.remaining_turns',99) WHERE id=?", handle.Agent)
					case "finalizer-revision":
						_, err = s.store.db.Exec("UPDATE action_attempts SET revision=revision+1 WHERE attempt_id=?", baseline.FinalizerAction.AttemptID)
					case "finalizer-successor":
						var actions []ActionAttempt
						actions, err = s.store.ActionAttempts(ctx, ac.RunID)
						if err == nil {
							for _, action := range actions {
								if action.Attempt.ID == baseline.FinalizerAction.AttemptID {
									action.Attempt.ID = randomID()
									action.Attempt.Number++
									action.Attempt.Status = RunStatusRunning
									action.Context.AttemptID, action.Context.Attempt = action.Attempt.ID, action.Attempt.Number
									action.State, action.Revision = "admitted", 1
									err = s.store.AdmitAction(ctx, action)
									break
								}
							}
						}
					case "current-policy":
						currentEngine.deny = true
					case "installed-policy":
						return fmt.Errorf("installed current-policy refusal on second full proof")
					case "external-cancel":
						_, err = s.store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", ac.RunID)
					case "cancel":
						cancel()
					case "owner":
						_, err = s.store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID)
					case "admission":
						_, err = s.store.db.Exec("DELETE FROM admission_requests WHERE run_id=?", ac.RunID)
					case "finalizing":
						_, err = s.store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", ac.RunID)
					case "runtime":
						_, err = s.store.db.Exec("INSERT INTO invocations(id,run_id,generation,state,record,updated) VALUES(?,?,?,'running',?,0)", randomID(), ac.RunID, ac.Generation, []byte(fmt.Sprintf(`{"logical_invocation_id":%q}`, handle.Messages[0].MessageID)))
					case "tool":
						_, err = s.store.db.Exec("INSERT INTO tool_calls(run_id,generation,invocation_id,call_id,server,tool,fingerprint,status,record) VALUES(?,?,?,'injury','fixture','fixture','fixture','uncertain','{}')", ac.RunID, ac.Generation, handle.Messages[0].MessageID)
					case "managed-hold":
						_, err = s.store.db.Exec("INSERT INTO usage_observations(invocation_id,observation_key,record) VALUES(?,?,?) ON CONFLICT(invocation_id,observation_key) DO UPDATE SET record=excluded.record", handle.Messages[0].MessageID, managedSDKAttemptKey, []byte(`{"managed_sdk_attempt":{"state":"running"}}`))
					case "active-manager":
						s.executor.Workers.mu.Lock()
						s.executor.Workers.active[handle.Agent] = func() {}
						s.executor.Workers.mu.Unlock()
					}
					mutationErr = err
					return err
				}
				s.store.nativePlanMu.Lock()
				s.store.nativePlanEngine = verifier
				s.store.nativePlanMu.Unlock()
				defer func() {
					s.executor.Workers.mu.Lock()
					delete(s.executor.Workers.active, handle.Agent)
					s.executor.Workers.mu.Unlock()
				}()
				got, err := s.readHelperPriorFinalizer(ctx, invocation)
				rejected = got == nil && err != nil
				if !injured || !rejected {
					return fmt.Errorf("final proof injury escaped %s: injured=%v rejected=%v err=%v", injury, injured, rejected, err)
				}
				return nil
			}, nativeHandleStage, priorProofSingleAssessment)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, _ = e.Run(ctx, req) // Injuries may invalidate later interpreter persistence.
			if !injured || !rejected || mutationErr != nil {
				t.Fatal("final fence not reached", injured, rejected, mutationErr)
			}
		})
	}
}

func TestPriorFinalizerRequestProofNativeOperationsUnchanged(t *testing.T) {
	checked := false
	e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		installed := &helperIdentityCountingVerifier{NativePlanVerifier: s.store.currentNativePlanVerifier()}
		s.store.nativePlanMu.Lock()
		s.store.nativePlanEngine = installed
		s.store.nativePlanMu.Unlock()
		var members int
		if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM runs WHERE id=? OR origin_id=?", ac.RunID, ac.RunID).Scan(&members); err != nil {
			return err
		}
		for i, close := range []bool{false, true, false} {
			before := installed.calls
			got, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, close)
			if err != nil {
				return err
			}
			if installed.calls-before != 3*members || got.Finalized != (i != 0) {
				return fmt.Errorf("standalone operation changed: close=%v callbacks=%d want=%d finalized=%v", close, installed.calls-before, 3*members, got.Finalized)
			}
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

func TestPriorFinalizerRequestProofRejectsDifferentNativeMemberBytes(t *testing.T) {
	checked := false
	e, _, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		if ac.StepID == "close" {
			_, err := s.nativeHandles(ctx, invocation, true)
			return err
		}
		got, err := s.readHelperPriorFinalizer(ctx, invocation)
		if err != nil {
			return err
		}
		view, _, bound, err := s.priorFinalizerView(ctx, invocation)
		if err != nil {
			return err
		}
		current := *got.CurrentRun
		current.OriginalAction = got.FinalizerAction
		id := got.NativeHandles.Handles[0].RunID
		var original []byte
		if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM runs WHERE id=?", id).Scan(&original); err != nil {
			return err
		}
		if _, err := s.store.db.ExecContext(ctx, "UPDATE runs SET record=json_set(CAST(record AS TEXT),'$.error','same scalar different bytes') WHERE id=?", id); err != nil {
			return err
		}
		audit, readErr := s.store.auditNativeHandlesObserved(ctx, &current, bound.Capture, view.identity)
		if _, err := s.store.db.ExecContext(ctx, "UPDATE runs SET record=? WHERE id=?", original, id); err != nil {
			return err
		}
		if audit != nil || readErr == nil {
			return fmt.Errorf("fresh SELECT substituted different decoded bytes")
		}
		// ABA after the rejected observation does not corrupt the private witness.
		audit, err = s.store.auditNativeHandlesObserved(ctx, &current, bound.Capture, view.identity)
		if err != nil || audit == nil {
			return fmt.Errorf("restored byte-exact member rejected: %v", err)
		}
		// Latest physical journal selection applies the transfer bound before it can
		// expose any record. A low test-only SQL bound avoids a huge fake artifact.
		var aid, status string
		var ar, jr []byte
		var revision int
		if err := s.store.db.QueryRowContext(ctx, priorFinalizerJournalSQL, 1, 1, ac.RunID, ac.JobID, "close", ac.Iteration).Scan(&aid, &status, &ar, &jr, &revision); err != nil {
			return err
		}
		if aid != got.FinalizerAction.AttemptID || len(ar) != 0 || len(jr) != 0 {
			return fmt.Errorf("journal transfer bound exposed a truncated/older record")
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

func TestPriorFinalizerRequestProofRetainsLostCompletionAliases(t *testing.T) {
	checked := false
	stage := strings.Replace(nativeHandleStage, "input: {exact: 9007199254740993}", "input: {exact: 9007199254740993}, output: {schema: {type: object}, repair-attempts: 0}", 1)
	e, store, req := nativeHandleFixtureWithRoot(t, nativeHandleRoot+priorReaderStep, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		if ac.StepID == "close" {
			_, err := s.nativeHandles(ctx, invocation, true)
			return err
		}
		out, err := s.readHelperPriorFinalizer(ctx, invocation)
		if err != nil {
			return err
		}
		owners := map[string]HelperNativeHandle{}
		aliases, messages := 0, 0
		for _, handle := range out.NativeHandles.Handles {
			owners[handle.AttemptID] = handle
			messages += len(handle.Messages)
			if handle.MessageOwnerAttemptID != handle.AttemptID {
				aliases++
				if len(handle.Messages) != 0 {
					return fmt.Errorf("recovered alias duplicated an actual message")
				}
			}
		}
		for _, handle := range out.NativeHandles.Handles {
			if handle.MessageOwnerAttemptID != handle.AttemptID {
				owner, ok := owners[handle.MessageOwnerAttemptID]
				if !ok || owner.AttemptStatus != RunStatusRunning || owner.Agent != handle.Agent || len(owner.Messages) != 1 {
					return fmt.Errorf("historical incomplete attempt was rewritten or omitted")
				}
			}
		}
		if !out.NativeHandles.Finalized || aliases != 1 || messages != 3 || len(out.NativeHandles.Handles) != 4 {
			return fmt.Errorf("prior-reader physical alias coverage differs")
		}
		checked = true
		return nil
	}, stage)
	if _, err := store.db.Exec(`CREATE TRIGGER prior_reader_lost_completion BEFORE UPDATE OF status ON attempts WHEN OLD.step_id='first' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'fixture lost native terminal write'); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err == nil || run == nil || checked {
		t.Fatal("original native completion fault absent", run, err)
	}
	if _, err = store.db.Exec("DROP TRIGGER prior_reader_lost_completion"); err != nil {
		t.Fatal(err)
	}
	resumed, err := e.Resume(ctx, run.ID, nil, true)
	if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || !checked {
		t.Fatal(resumed, checked, err)
	}
}

type priorMutableCurrentEngine struct {
	AgentRunner
	NativePlanEngine
	store               *SQLiteStore
	finalizer           string
	mutateJournal, seen bool
}

func (e *priorMutableCurrentEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := e.NativePlanEngine.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	name := containerActionName("workflows/main.yml", "finalize", "close")
	contract, ok := snap.ActionContracts[name]
	if !ok {
		return nil
	}
	contract.Implementation = "foreign-after-current-verification"
	snap.ActionContracts[name] = contract
	e.seen = true
	if e.mutateJournal {
		_, err := e.store.db.ExecContext(ctx, "UPDATE action_attempts SET record=json_set(CAST(record AS TEXT),'$.contract.implementation',?) WHERE attempt_id=?", contract.Implementation, e.finalizer)
		return err
	}
	return nil
}

func TestPriorFinalizerRequestProofOwnsContractBytesAfterCallbacks(t *testing.T) {
	for _, mutateJournal := range []bool{false, true} {
		t.Run(fmt.Sprint(mutateJournal), func(t *testing.T) {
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
				var original []byte
				if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM action_attempts WHERE attempt_id=?", baseline.FinalizerAction.AttemptID).Scan(&original); err != nil {
					return err
				}
				current := &priorMutableCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine), store: s.store, finalizer: baseline.FinalizerAction.AttemptID, mutateJournal: mutateJournal}
				s.executor.Agents = current
				old, oldErr := s.priorFinalizerSixProofReference(ctx, invocation)
				if _, err := s.store.db.ExecContext(ctx, "UPDATE action_attempts SET record=? WHERE attempt_id=?", original, current.finalizer); err != nil {
					return err
				}
				// The exact old oracle either rejects an unchanged contract because its
				// callback alias was poisoned, or accepts a matching corrupted journal.
				if !current.seen || mutateJournal && (oldErr != nil || old == nil) || !mutateJournal && (oldErr == nil || old != nil) {
					return fmt.Errorf("mutable reference oracle not reached: journal=%v seen=%v proof=%v err=%v", mutateJournal, current.seen, old != nil, oldErr)
				}
				got, readErr := s.readHelperPriorFinalizer(ctx, invocation)
				if _, err := s.store.db.ExecContext(ctx, "UPDATE action_attempts SET record=? WHERE attempt_id=?", original, current.finalizer); err != nil {
					return err
				}
				if mutateJournal {
					if readErr == nil || got != nil {
						return fmt.Errorf("callback alias authenticated a corrupted original contract")
					}
				} else if readErr != nil || got == nil || !got.NativeHandles.Finalized {
					return fmt.Errorf("callback alias poisoned owned original contract: %v", readErr)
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
		})
	}
}
