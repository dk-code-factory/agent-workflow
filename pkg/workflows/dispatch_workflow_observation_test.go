package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func workflowReadExpected(t *testing.T, e *Executor, store *SQLiteStore, run *Run, p DispatchProvenance) DispatchWorkflowReadExpected {
	t.Helper()
	bound, err := store.ReadNativePlanExecution(t.Context(), run.ID, run.NativePlanSHA)
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return DispatchWorkflowReadExpected{PlanIdentity: run.NativePlanSHA, Provenance: p, PackageDigest: snap.Package.Digest, Inputs: snap.Inputs, SecretRefs: snap.SecretRefs, Entry: bound.Entry, SourceIdentity: bound.Capture.Identity(), EngineSHA256: digestBytes(bound.Engine)}
}

type workflowReadAdvancingVerifier struct {
	NativePlanVerifier
	store *SQLiteStore
	calls int
}

func (v *workflowReadAdvancingVerifier) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	v.calls++
	// A real checkpoint update remains independently valid on the next pass.
	// Arbitrary trailing bytes would correctly become corruption, not progress.
	run.Outputs = map[string]any{"observation_counter": v.calls}
	return v.store.Save(ctx, &run)
}

func TestWorkflowReadExpectedContinuousAdvanceEndsAtOriginalCallerDeadline(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	v := &workflowReadAdvancingVerifier{NativePlanVerifier: store.currentNativePlanVerifier(), store: store}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := e.WaitDispatcherWorkflowRead(ctx, run.ID, expected)
	if got != nil || !errors.Is(err, context.DeadlineExceeded) || v.calls < 2 {
		t.Fatal("advancing observation extended caller or published partial status", got, err, v.calls)
	}
}

func TestWorkflowReadExpectedWaitDoesNotRetryAuthorityOrCorruptState(t *testing.T) {
	for _, injury := range []string{"owner", "generation", "member-removed", "corrupt", "admission", "source", "policy"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, ctx, ac, capture := sourceClosureEndpoint(t, true)
			_, snap, err := store.Load(ctx, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			expected := workflowReadExpected(t, s.executor, store, root, *snap.Package.Dispatch)
			v := &helperObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			writer := make(chan error, 1)
			go func() {
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					writer <- ctx.Err()
					return
				}
				var err error
				switch injury {
				case "owner":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET owner='foreign' WHERE id=?", root.ID)
				case "generation":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
				case "member-removed":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET origin_id='foreign' WHERE id=?", ac.RunID)
				case "corrupt":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot='{' WHERE id=?", root.ID)
				case "admission":
					_, err = store.db.ExecContext(ctx, "DELETE FROM admission_requests WHERE request_id=?", expected.Provenance.AdmissionRequestID())
				case "source": // Removing the source's independently owned journal link must fail a new proof.
					_, err = store.db.ExecContext(ctx, "DELETE FROM run_helper_assets WHERE run_id=? AND asset_id=?", root.ID, capture.SourceManifest().ID)
					if err == nil {
						_, err = store.db.ExecContext(ctx, "UPDATE runs SET record=record || ' ' WHERE id=?", root.ID)
					}
				case "policy":
					s.executor.Agents.(*envelopeExecutionEngine).denied = true
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET record=record || ' ' WHERE id=?", root.ID)
				}
				v.joined <- err
				writer <- err
			}()
			got, err := s.executor.WaitDispatcherWorkflowRead(ctx, root.ID, expected)
			if w := <-writer; w != nil {
				t.Fatal(w)
			}
			if got != nil || err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("authority/corruption became continuing retry", got, err, v.calls)
			}
		})
	}
}

// Keep the standard sql error domain distinguishable from the private row
// advancement marker; storage failures never become retryable observations.
func TestWorkflowReadExpectedMissingAdmissionIsNotAdvance(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	if _, err := store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", p.AdmissionRequestID()); err != nil {
		t.Fatal(err)
	}
	got, err := e.WaitDispatcherWorkflowRead(t.Context(), run.ID, expected)
	if got != nil || !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(got, err)
	}
}

func TestWorkflowReadExpectedSingleFreshFamilyAndDeclaredOutputs(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}, exact: {value: '${{ 9007199254740993 }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	run.Status = RunStatusSucceeded
	run.FinishedAt = time.Now().UTC()
	run.Outputs = map[string]any{"complete": false, "exact": json.Number("9007199254740993"), "undeclared": "never-return"}
	saveWorkflowResult(t, store, run)
	expected := workflowReadExpected(t, e, store, run, p)
	v := &helperIdentityCountingVerifier{NativePlanVerifier: store.currentNativePlanVerifier()}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	if got, err := e.LookupDispatcherWorkflow(t.Context(), expected); err != nil || got.RunID != run.ID || v.calls != 1 {
		t.Fatal(got, err, v.calls)
	}
	if got, err := e.ReadDispatcherWorkflowStatus(t.Context(), run.ID, expected); err != nil || !got.Succeeded || v.calls != 2 {
		t.Fatal(got, err, v.calls)
	}
	for i := 3; i <= 4; i++ {
		got, err := e.ReadDispatcherWorkflowResult(t.Context(), run.ID, expected)
		if err != nil || !got.Ready || got.Outputs["complete"] != false || len(got.Outputs) != 2 || v.calls != i {
			t.Fatal(got, err, v.calls)
		}
		raw, _ := json.Marshal(got)
		if !strings.Contains(string(raw), "9007199254740993") || strings.Contains(string(raw), "never-return") {
			t.Fatal(string(raw))
		}
		got.Outputs["complete"] = "caller-mutated"
	}
}

func TestWorkflowReadExpectedDetachesReentrantComparisonMaps(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	current := &helperSourceCurrentEngine{AgentRunner: e.Agents, NativePlanEngine: e.Agents.(NativePlanEngine), during: func() error { expected.Inputs["count"] = json.Number("1"); return nil }}
	e.Agents = current
	if got, err := e.ReadDispatcherWorkflowStatus(t.Context(), run.ID, expected); err != nil || got == nil {
		t.Fatal("caller mutation altered in-flight comparisons", got, err)
	}
	if got, err := e.ReadDispatcherWorkflowStatus(t.Context(), run.ID, expected); err == nil || got != nil {
		t.Fatal("prior observation authorized a changed later request", got, err)
	}
}

type workflowReadMutatingEngine struct {
	AgentRunner
	NativePlanEngine
	calls int
}

func (v *workflowReadMutatingEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := v.NativePlanEngine.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	v.calls++
	if run.Outputs != nil {
		run.Outputs["complete"] = "forged callback value"
	}
	return nil
}

func TestWorkflowReadExpectedNeverConsumesVerifierOutputAliases(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	run.Status = RunStatusSucceeded
	run.FinishedAt = time.Now().UTC()
	run.Outputs = map[string]any{"complete": false}
	saveWorkflowResult(t, store, run)
	expected := workflowReadExpected(t, e, store, run, p)
	v := &workflowReadMutatingEngine{AgentRunner: e.Agents, NativePlanEngine: e.Agents.(NativePlanEngine)}
	e.Agents = v
	store.nativePlanMu.Lock()
	store.nativePlanEngine = executorPlanVerifier{executor: e, engine: v}
	store.nativePlanMu.Unlock()
	got, err := e.ReadDispatcherWorkflowResult(t.Context(), run.ID, expected)
	if err != nil || got == nil || got.Outputs["complete"] != false || v.calls != 1 {
		t.Fatal("callback alias replaced persisted output", got, err, v.calls)
	}
}

func TestWorkflowReadExpectedPrivateRootBytesRejectSQLABAAliases(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	run.Status = RunStatusSucceeded
	run.FinishedAt = time.Now().UTC()
	run.Outputs = map[string]any{"complete": false}
	saveWorkflowResult(t, store, run)
	_ = workflowReadExpected(t, e, store, run, p)
	family, err := store.newHelperIdentityFamily(t.Context(), run.ID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	view := &verifiedNativePlanRead{id: run.ID, identity: family}
	if _, _, _, err = e.loadVerifiedNativePlanRead(t.Context(), run.ID, view); err != nil {
		t.Fatal(err)
	}
	original := append([]byte(nil), family.rows[run.ID].record...)
	forged, _, _, err := store.loadNativePlanCheckpoint(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	forged.Outputs = map[string]any{"complete": "forged-intermediate"}
	middle, err := marshalRunRecord(forged)
	if err != nil {
		t.Fatal(err)
	}
	installed, restore, joined := make(chan error, 1), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := store.db.Exec("UPDATE runs SET record=? WHERE id=?", middle, run.ID)
		installed <- err
		<-restore
		_, err = store.db.Exec("UPDATE runs SET record=? WHERE id=?", original, run.ID)
		joined <- err
	}()
	if err = <-installed; err != nil {
		close(restore)
		<-joined
		t.Fatal(err)
	}
	// Reproduce the rejected fresh-SELECT approach against actual transient
	// SQL bytes: a later equality fence alone cannot authenticate its data.
	unsafeRun, _, _, unsafeErr := store.loadNativePlanCheckpoint(t.Context(), run.ID)
	privateRun, _, _, privateErr := decodeDispatcherWorkflowRoot(family, run.ID)
	close(restore)
	if err = <-joined; err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = family.checkRows(t.Context(), tx); err != nil {
		t.Fatal("exact restored final row should match original proof", err)
	}
	if unsafeErr != nil || unsafeRun.Outputs["complete"] != "forged-intermediate" {
		t.Fatal("ABA pre-fix causal control did not observe intermediate SQL", unsafeRun, unsafeErr)
	}
	if privateErr != nil || privateRun.Outputs["complete"] != false {
		t.Fatal("intermediate SQL replaced private verified output", privateRun, privateErr)
	}
}

func TestWorkflowReadExpectedRejectsForeignComparisons(t *testing.T) {
	for _, injury := range []string{"plan", "entry", "source", "engine", "package", "provenance", "input", "secret", "capture", "run"} {
		t.Run(injury, func(t *testing.T) {
			store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
			e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
			expected := workflowReadExpected(t, e, store, run, p)
			id := run.ID
			switch injury {
			case "plan":
				expected.PlanIdentity = strings.Repeat("a", 64)
			case "entry":
				expected.Entry = "workflows/foreign.yml"
			case "source":
				expected.SourceIdentity = strings.Repeat("a", 64)
			case "engine":
				expected.EngineSHA256 = strings.Repeat("a", 64)
			case "package":
				expected.PackageDigest = strings.Repeat("a", 64)
			case "provenance":
				expected.Provenance.HostDigest = strings.Repeat("a", 64)
			case "input":
				expected.Inputs = map[string]any{"count": json.Number("9007199254740992")}
			case "secret":
				expected.SecretRefs = map[string]string{"foreign": "reference"}
			case "capture":
				expected.CaptureIdentity = strings.Repeat("a", 64)
			case "run":
				id = strings.Repeat("a", 32)
			}
			if got, err := e.ReadDispatcherWorkflowStatus(t.Context(), id, expected); err == nil || got != nil {
				t.Fatal("foreign expected data authorized read", got, err)
			}
		})
	}
}

func TestWorkflowReadExpectedFinalFenceRejectsConcurrentFamilyChanges(t *testing.T) {
	for _, injury := range []string{"row", "member-added", "admission", "cancel"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, ctx, _, _ := sourceClosureEndpoint(t, true)
			_, snap, err := store.Load(ctx, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			expected := workflowReadExpected(t, s.executor, store, root, *snap.Package.Dispatch)
			foreign, _ := taskStateRun(t, store, "")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			v := &helperObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					return
				}
				var err error
				switch injury {
				case "row":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=snapshot || ' ' WHERE id=?", root.ID)
				case "member-added":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET origin_id=? WHERE id=?", root.ID, foreign.ID)
				case "admission":
					_, err = store.db.ExecContext(ctx, "DELETE FROM admission_requests WHERE request_id=?", expected.Provenance.AdmissionRequestID())
				case "cancel":
					cancel()
				}
				v.joined <- err
			}()
			got, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
			cancel()
			<-done
			if err == nil || got != nil || v.calls != 2 {
				t.Fatal("intervening mutation escaped final read", got, err, v.calls)
			}
		})
	}
}

func TestWorkflowReadExpectedWaitRemainsBoundedAndFresh(t *testing.T) {
	s, store, root, p, current, ready := workflowWaitFixture(t)
	expected := workflowReadExpected(t, s.executor, store, root, p)
	// Installing the exact expected values cannot refresh an expired caller.
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if got, err := s.executor.WaitDispatcherWorkflowRead(expired, root.ID, expected); err == nil || got != nil {
		t.Fatal(got, err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	done := make(chan workflowWaitResult, 1)
	go func() {
		value, err := s.executor.WaitDispatcherWorkflowRead(ctx, root.ID, expected)
		done <- workflowWaitResult{value, err}
	}()
	<-ready
	before := current.calls.Load()
	current.deny.Store(true)
	if _, err := store.db.Exec("UPDATE runs SET updated=updated || 'changed' WHERE id=?", root.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err == nil || result.status != nil {
			t.Fatal("changed policy escaped wait", result)
		}
	case <-ctx.Done():
		t.Fatal("changed marker did not complete bounded wait")
	}
	if current.calls.Load() < before {
		t.Fatal("invalid verification count")
	}
}

func TestWorkflowReadExpectedWaitReturnsOnlyFreshTerminalAndImmediateFallback(t *testing.T) {
	for _, mode := range []string{"terminal-change", "no-deadline", "expired-terminal-read"} {
		t.Run(mode, func(t *testing.T) {
			s, store, root, p, current, ready := workflowWaitFixture(t)
			expected := workflowReadExpected(t, s.executor, store, root, p)
			if mode == "no-deadline" {
				value, err := s.executor.WaitDispatcherWorkflowRead(t.Context(), root.ID, expected)
				if err != nil || value == nil || value.Terminal || current.calls.Load() != 2 {
					t.Fatal(value, err, current.calls.Load())
				}
				return
			}
			if mode == "expired-terminal-read" {
				if _, err := store.db.Exec("UPDATE runs SET status='succeeded',record=json_set(CAST(record AS TEXT),'$.status','succeeded'),updated='terminal' WHERE id=?", root.ID); err != nil {
					t.Fatal(err)
				}
				// A fresh bounded read of an already terminal root does not borrow a
				// past execution context; it still fully verifies the original root.
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				value, err := s.executor.WaitDispatcherWorkflowRead(ctx, root.ID, expected)
				if err != nil || value == nil || !value.Terminal || current.calls.Load() != 2 {
					t.Fatal(value, err, current.calls.Load())
				}
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan workflowWaitResult, 1)
			go func() {
				v, err := s.executor.WaitDispatcherWorkflowRead(ctx, root.ID, expected)
				done <- workflowWaitResult{v, err}
			}()
			<-ready
			// The marker is sampled before the entry proof, so even a write here
			// before that proof returns must trigger a new complete observation.
			if _, err := store.db.Exec("UPDATE runs SET status='succeeded',record=json_set(CAST(record AS TEXT),'$.status','succeeded'),updated='terminal' WHERE id=?", root.ID); err != nil {
				t.Fatal(err)
			}
			result := <-done
			if result.err != nil || result.status == nil || !result.status.Terminal || current.calls.Load() < 4 {
				t.Fatal(result.status, result.err, current.calls.Load())
			}
		})
	}
}
