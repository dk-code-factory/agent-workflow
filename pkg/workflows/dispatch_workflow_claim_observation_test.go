package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Pause the first full installed proof after its actual comparison; the writer
// uses the real Claim transaction, including its own independent verification.
type workflowClaimObservationBarrier struct {
	NativePlanVerifier
	calls  atomic.Int32
	ready  chan struct{}
	joined chan error
}

func (v *workflowClaimObservationBarrier) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	if v.calls.Add(1) == 1 {
		close(v.ready)
		select {
		case err := <-v.joined:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
func TestWorkflowPublicLookupAcceptsFreshProofAfterOriginalRootClaim(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			done <- ctx.Err()
			return
		}
		claimed := *run
		claimed.Status = RunStatusRunning
		err := store.Claim(ctx, &claimed, RunStatusQueued)
		v.joined <- err
		done <- err
	}()
	got, err := e.LookupDispatcherWorkflow(ctx, expected)
	if writer := <-done; writer != nil {
		t.Fatal("actual Claim writer", writer)
	}
	// A subsequent independent public read must still accept the unchanged
	// admitted family. No helper/native step or boundary was executed.
	fresh, freshErr := e.LookupDispatcherWorkflow(ctx, expected)
	if freshErr != nil || fresh == nil || fresh.RunID != run.ID {
		t.Fatal("fresh postclaim proof", fresh, freshErr)
	}
	if err != nil || got == nil || got.RunID != run.ID {
		t.Fatalf("public original-root observation failed normal Claim: got=%v err=%v; fresh second proof succeeded, verified callbacks=%d", got, err, v.calls.Load())
	}
}

func workflowPublicChildFixture(t *testing.T, ordered ...bool) (*Executor, *SQLiteStore, *Run, DispatchWorkflowReadExpected, *Run, Snapshot) {
	t.Helper()
	rootSource := "on: {workflow_call: {inputs: {count: {type: number, required: true}}}}\njobs:\n  call:\n    uses: workflows/child.yml\n    with: {count: '${{ inputs.count }}'}\n"
	if len(ordered) > 2 && ordered[2] {
		rootSource += "    repeat: {max-attempts: 2, until: '${{ iteration.number == 2 }}'}\n"
	}
	if len(ordered) > 0 && ordered[0] {
		rootSource += "    for-each: {items: [one], key: '${{ item }}'}\n"
	}
	e, store, engine, _, req := envelopeBoundFixture(t, rootSource, "")
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		if len(ordered) > 1 && ordered[1] {
			record.Sources = append(record.Sources,
				NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/leaf.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {count: {type: number, required: true}}}}\njobs: {work: {steps: [{id: forbidden, run: forbidden-live-command, shell: sh}]}}\n")}},
				NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {count: {type: number, required: true}}}}\njobs: {nested: {uses: workflows/leaf.yml, with: {count: '${{ inputs.count }}'}}}\n")}})
			return
		}
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {count: {type: number, required: true}}}}\njobs: {work: {steps: [{id: forbidden, run: forbidden-live-command, shell: sh}]}}\n")}})
	})
	entries := []AssetInput{}
	paths := []string{}
	for _, source := range req.NativePlan.Capture.Record().Sources {
		entries = append(entries, source.Input)
		paths = append(paths, source.Input.Path)
	}
	bundle, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	p := DispatchProvenance{Version: 1, RequestID: "public-child-original", Purpose: "workflow", RequestDigest: strings.Repeat("1", 64), WorkspaceDigest: strings.Repeat("2", 64), SourceDigest: strings.Repeat("3", 64), HostDigest: strings.Repeat("4", 64), Skill: "review"}
	binding := PackageBinding{Version: 1, Name: "child-fixture", PackageVersion: "1.0.0", EngineVersion: "1.0.0", Skill: "review", Workflow: req.Ref, Digest: bundle.ID, Dispatch: &p}
	req.Package = &PackageSource{Binding: binding, Entries: entries}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Inputs = map[string]any{"count": json.Number("9007199254740993")}
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: binding, Paths: paths}
		record.Selection.Envelope.RequestID = p.RequestID
	})
	root, err := e.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	expected := workflowReadExpected(t, e, store, root, p)
	_, snap, err := store.Load(t.Context(), root.ID)
	if err != nil {
		t.Fatal(err)
	}
	childIteration := 1
	if len(ordered) > 2 && ordered[2] {
		childIteration = 2
	}
	child := &Run{Version: 1, ID: reusableChildID(root.ID, "call", childIteration), OriginID: root.ID, NativePlanSHA: root.NativePlanSHA, WorkflowRef: "workflows/child.yml", Status: RunStatusQueued, StartedAt: root.StartedAt, Jobs: map[string]JobExecution{}}
	childSnap := snap
	childSnap.RequestID = ""
	childSnap.NativePlan = nativePlanChildBinding(snap.NativePlan)
	childSnap.ReusableInvocation = &reusableInvocation{ParentRunID: root.ID, JobID: "call", Iteration: childIteration}
	if len(ordered) > 0 && ordered[0] {
		e.Roles = snap.Roles
		plan, x := e.iterationPlan("call", snap.Definitions[root.WorkflowRef].Jobs["call"], snap.Inputs, RunRequest{runID: root.ID, Metadata: snap.Metadata, Execution: snap.Execution, actionContracts: snap.ActionContracts}, nil, snap.Definitions)
		if x != nil {
			t.Fatal(x)
		}
		if x = store.PinIteration(t.Context(), plan); x != nil {
			t.Fatal(x)
		}
		item := IterationItemResult{PlanFingerprint: plan.Fingerprint, Key: plan.Items[0].Key, Number: 1, Attempt: 1, Status: "pending"}
		item.ChildID = iterationChildID(root.ID, "call", item.Key, item.Attempt)
		item.Fingerprint = iterationResultHash(item)
		if x = store.AppendIteration(t.Context(), root.ID, "call", item); x != nil {
			t.Fatal(x)
		}
		child.ID = item.ChildID
		childSnap.ReusableInvocation = nil
		childSnap.Inputs = plan.Items[0].Inputs
		childSnap.Metadata, _ = cloneJSONValue(snap.Metadata).(map[string]any)
		childSnap.Metadata["iteration_ancestors"] = []any{item.ChildID}
		childSnap.Metadata["iteration_logical_run_id"] = actionHash([]any{root.ID, "call", item.Key})
	}
	e.nativePlan = req.NativePlan
	if err = e.stageNativePlanOccurrence(t.Context(), *child, &childSnap); err != nil {
		t.Fatal("actual child occurrence", err)
	}
	return e, store, root, expected, child, childSnap
}
func TestWorkflowPublicLookupAcceptsFreshProofAfterReusableChildAdmission(t *testing.T) {
	e, store, root, expected, child, snap := workflowPublicChildFixture(t)
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			done <- ctx.Err()
			return
		}
		err := store.Admit(ctx, child, snap)
		v.joined <- err
		done <- err
	}()
	got, err := e.LookupDispatcherWorkflow(ctx, expected)
	if writer := <-done; writer != nil {
		t.Fatal("actual reusable admission", writer)
	}
	fresh, freshErr := e.LookupDispatcherWorkflow(ctx, expected)
	if freshErr != nil || fresh == nil || fresh.RunID != root.ID {
		t.Fatal("fresh postadmission proof", fresh, freshErr)
	}
	if err != nil || got == nil {
		t.Fatalf("public read failed normal captured child admission: %v; fresh subsequent full proof succeeded", err)
	}
}

func TestWorkflowPublicClaimStatusResultAndNoDeadline(t *testing.T) {
	for _, method := range []string{"status", "result", "no-deadline", "status-progress", "result-progress", "no-deadline-progress"} {
		t.Run(method, func(t *testing.T) {
			baseMethod := strings.TrimSuffix(method, "-progress")
			store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
			e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
			expected := workflowReadExpected(t, e, store, run, p)
			v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			writerCtx := ctx
			if baseMethod == "no-deadline" {
				ctx = context.WithoutCancel(ctx)
			}
			done := make(chan error, 1)
			go func() {
				select {
				case <-v.ready:
				case <-writerCtx.Done():
					v.joined <- writerCtx.Err()
					done <- writerCtx.Err()
					return
				}
				claimed := *run
				claimed.Status = RunStatusRunning
				err := store.Claim(writerCtx, &claimed, RunStatusQueued)
				// A scheduler can publish its first job checkpoint after Claim
				// before this reader reaches its final row fence.
				if err == nil && strings.HasSuffix(method, "-progress") {
					claimed.Jobs = map[string]JobExecution{"work": {Status: RunStatusRunning}}
					err = store.Save(fenceContext(writerCtx, &claimed), &claimed)
				}
				v.joined <- err
				done <- err
			}()
			var err error
			present := false
			switch baseMethod {
			case "status":
				r, x := e.ReadDispatcherWorkflowStatus(ctx, run.ID, expected)
				err = x
				present = r != nil && r.Workflow.RunID == run.ID && !r.Terminal
			case "result":
				r, x := e.ReadDispatcherWorkflowResult(ctx, run.ID, expected)
				err = x
				present = r != nil && r.Workflow.RunID == run.ID && !r.Ready
			case "no-deadline":
				r, x := e.LookupDispatcherWorkflow(ctx, expected)
				err = x
				present = r != nil
			}
			if w := <-done; w != nil {
				t.Fatal(w)
			}
			if baseMethod == "no-deadline" {
				if present || !errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) || v.calls.Load() != 2 {
					t.Fatal("unbounded read retried or returned partial view", present, err, v.calls.Load())
				}
				return
			}
			if err != nil || !present || v.calls.Load() < 3 {
				t.Fatal("claim did not receive fresh full proof", present, err, v.calls.Load())
			}
		})
	}
}

func TestWorkflowPublicClaimDoesNotRetryChangedAuthority(t *testing.T) {
	for _, injury := range []string{"source-link", "snapshot", "admission", "policy", "cancel", "owner-replacement", "generation", "started-at", "workflow-ref"} {
		t.Run(injury, func(t *testing.T) {
			store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
			e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
			expected := workflowReadExpected(t, e, store, run, p)
			if injury == "owner-replacement" {
				run.Status = RunStatusRunning
				if err := store.Claim(t.Context(), run, RunStatusQueued); err != nil {
					t.Fatal(err)
				}
			}
			v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					done <- ctx.Err()
					return
				}
				claimed := *run
				var err error
				if injury != "owner-replacement" {
					claimed.Status = RunStatusRunning
					err = store.Claim(ctx, &claimed, RunStatusQueued)
				}
				if err == nil {
					switch injury {
					case "source-link":
						_, snap, _, x := store.loadNativePlanCheckpoint(ctx, run.ID)
						err = x
						if err == nil {
							_, err = store.db.ExecContext(ctx, "DELETE FROM run_helper_assets WHERE run_id=? AND asset_id=?", run.ID, snap.NativePlan.Source.ID)
						}
					case "snapshot":
						_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot='{' WHERE id=?", run.ID)
					case "admission":
						_, err = store.db.ExecContext(ctx, "DELETE FROM admission_requests WHERE request_id=?", expected.Provenance.AdmissionRequestID())
					case "policy":
						e.Agents.(*envelopeExecutionEngine).denied = true
					case "cancel":
						cancel()
					case "owner-replacement":
						claimed.Owner = "replacement"
						raw, x := marshalRunRecord(&claimed)
						err = x
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET owner=?,record=? WHERE id=?", claimed.Owner, raw, run.ID)
						}
					case "started-at", "workflow-ref":
						claimed.Jobs = map[string]JobExecution{"work": {Status: RunStatusRunning}}
						if injury == "started-at" {
							claimed.StartedAt = claimed.StartedAt.Add(time.Second)
						} else {
							claimed.WorkflowRef = "workflows/other.yml"
						}
						err = store.Save(fenceContext(ctx, &claimed), &claimed)
					case "generation":
						claimed.Generation++
						raw, x := marshalRunRecord(&claimed)
						err = x
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET generation=?,record=? WHERE id=?", claimed.Generation, raw, run.ID)
						}
					}
				}
				v.joined <- err
				done <- err
			}()
			got, err := e.LookupDispatcherWorkflow(ctx, expected)
			if w := <-done; w != nil {
				t.Fatal("writer", w)
			}
			if got != nil || err == nil || errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) {
				t.Fatal("changed authority became accepted/retry tag", got, err, v.calls.Load())
			}
		})
	}
}

func TestWorkflowPublicNewChildRefusesInvalidBinding(t *testing.T) {
	for _, injury := range []string{"malformed", "foreign-origin", "foreign-source", "foreign-parent", "expired"} {
		t.Run(injury, func(t *testing.T) {
			e, store, _, expected, child, snap := workflowPublicChildFixture(t)
			v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					done <- ctx.Err()
					return
				}
				err := store.Admit(ctx, child, snap)
				if err == nil {
					switch injury {
					case "malformed":
						_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot='{' WHERE id=?", child.ID)
					case "foreign-origin":
						child.OriginID = "foreign"
						raw, x := marshalRunRecord(child)
						err = x
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET record=? WHERE id=?", raw, child.ID)
						}
					case "foreign-source":
						snap.NativePlan.Source.ID = strings.Repeat("f", 64)
						raw, x := json.Marshal(snap)
						err = x
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=? WHERE id=?", raw, child.ID)
						}
					case "foreign-parent":
						snap.ReusableInvocation.ParentRunID = "foreign"
						raw, x := json.Marshal(snap)
						err = x
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=? WHERE id=?", raw, child.ID)
						}
					case "expired":
						cancel()
					}
				}
				v.joined <- err
				done <- err
			}()
			got, err := e.LookupDispatcherWorkflow(ctx, expected)
			if w := <-done; w != nil {
				t.Fatal("writer", w)
			}
			if got != nil || err == nil || errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) {
				t.Fatal("unverified new member accepted", got, err, v.calls.Load())
			}
		})
	}
}

func TestWorkflowPublicContinuousCheckpointAdvanceKeepsOriginalEnd(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	v := &workflowReadAdvancingVerifier{NativePlanVerifier: store.currentNativePlanVerifier(), store: store}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	got, err := e.LookupDispatcherWorkflow(ctx, expected)
	if got != nil || !errors.Is(err, context.DeadlineExceeded) || v.calls < 2 {
		t.Fatal("continuously advancing view escaped original end", got, err, v.calls)
	}
}

func TestWorkflowPublicLookupAcceptsFreshProofAfterOriginalCompletion(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	run.Status = RunStatusRunning
	if err := store.Claim(t.Context(), run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			done <- ctx.Err()
			return
		}
		completed := *run
		completed.Status = RunStatusSucceeded
		completed.FinishedAt = time.Now().UTC()
		completed.Outputs = map[string]any{"complete": false}
		err := store.Save(ctx, &completed)
		v.joined <- err
		done <- err
	}()
	got, err := e.ReadDispatcherWorkflowResult(ctx, run.ID, expected)
	if w := <-done; w != nil {
		t.Fatal(w)
	}
	fresh, freshErr := e.ReadDispatcherWorkflowResult(ctx, run.ID, expected)
	if freshErr != nil || fresh == nil || !fresh.Succeeded || !fresh.Ready {
		t.Fatal("fresh completed proof", fresh, freshErr)
	}
	if err != nil || got == nil || !got.Succeeded || !got.Ready || got.Outputs["complete"] != false {
		t.Fatalf("public result failed real terminal owner release: got=%v err=%v; fresh result succeeded", got, err)
	}
}

type workflowCompletionBoundary struct {
	*boundCommandBoundary
	entered chan struct{}
	release chan struct{}
}

func (b *workflowCompletionBoundary) RunCommand(ctx context.Context, r CommandRequest) (map[string]any, error) {
	close(b.entered)
	select {
	case <-b.release:
		return b.boundCommandBoundary.RunCommand(ctx, r)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func TestWorkflowPublicResultCrossesActualCompletedCheckpoint(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	// The original command remains behind the deterministic Go boundary. No
	// process/native/provider/helper runs; the interpreter and journals are real.
	boundary := &workflowCompletionBoundary{boundCommandBoundary: e.Boundary.(*boundCommandBoundary), entered: make(chan struct{}), release: make(chan struct{})}
	e.Boundary = boundary
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	completed := make(chan error, 1)
	go func() {
		r, err := e.Resume(ctx, run.ID, nil, false)
		if err == nil && (r == nil || r.Status != RunStatusSucceeded) {
			err = fmt.Errorf("actual fixture not completed: %v", r)
		}
		completed <- err
	}()
	select {
	case <-boundary.entered:
	case <-ctx.Done():
		t.Fatal("command barrier", ctx.Err())
	}
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	done := make(chan error, 1)
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			done <- ctx.Err()
			return
		}
		close(boundary.release)
		err := <-completed
		v.joined <- err
		done <- err
	}()
	got, err := e.ReadDispatcherWorkflowResult(ctx, run.ID, expected)
	if writer := <-done; writer != nil {
		t.Fatal(writer)
	}
	fresh, x := e.ReadDispatcherWorkflowResult(ctx, run.ID, expected)
	if x != nil || fresh == nil || !fresh.Ready {
		t.Fatal("fresh final proof", fresh, x)
	}
	if err != nil || got == nil || !got.Succeeded || !got.Ready || got.Outputs["complete"] != false {
		t.Fatalf("public result rejected real completed journal: %v %v; independent final proof succeeded", got, err)
	}
	attempts, x := store.Attempts(ctx, run.ID)
	if x != nil || len(attempts) != 1 || attempts[0].Status != RunStatusSucceeded || boundary.calls != 1 {
		t.Fatal("actual durable step was not completed once", attempts, x, boundary.calls)
	}
}

func TestWorkflowPublicLookupAcceptsFreshProofAfterOrderedChildAdmission(t *testing.T) {
	e, store, root, expected, child, snap := workflowPublicChildFixture(t, true)
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			done <- ctx.Err()
			return
		}
		err := store.Admit(ctx, child, snap)
		v.joined <- err
		done <- err
	}()
	got, err := e.LookupDispatcherWorkflow(ctx, expected)
	if writer := <-done; writer != nil {
		t.Fatal("actual ordered admission", writer)
	}
	fresh, freshErr := e.LookupDispatcherWorkflow(ctx, expected)
	if freshErr != nil || fresh == nil || fresh.RunID != root.ID {
		t.Fatal("fresh postadmission proof", fresh, freshErr)
	}
	if err != nil || got == nil {
		t.Fatalf("public read failed normal captured child admission: %v; fresh subsequent full proof succeeded", err)
	}
}

// Each mutation happens after actual child admission and before the reader's
// final transaction. Independent ordered journals are evidence, never inferred
// from a child ID or an otherwise valid source envelope.
func TestWorkflowPublicOrderedChildRefusesInvalidJournal(t *testing.T) {
	for _, injury := range []string{"missing-admission", "malformed-admission", "wrong-plan", "foreign-journal-parent", "changed-input", "missing-source-link"} {
		t.Run(injury, func(t *testing.T) {
			e, store, root, expected, child, snap := workflowPublicChildFixture(t, true)
			v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					done <- ctx.Err()
					return
				}
				err := store.Admit(ctx, child, snap)
				if err == nil {
					switch injury {
					case "missing-admission":
						_, err = store.db.ExecContext(ctx, "DELETE FROM iteration_attempts WHERE run_id=?", root.ID)
					case "malformed-admission":
						_, err = store.db.ExecContext(ctx, "UPDATE iteration_attempts SET record='{' WHERE run_id=?", root.ID)
					case "foreign-journal-parent", "wrong-plan":
						var plan IterationPlan
						plan, err = store.IterationPlan(ctx, root.ID, "call")
						if err == nil {
							if injury == "foreign-journal-parent" {
								plan.RunID = "foreign"
							} else {
								plan.Fingerprint = strings.Repeat("f", 64)
							}
							var raw []byte
							raw, err = json.Marshal(plan)
							if err == nil {
								_, err = store.db.ExecContext(ctx, "UPDATE iteration_plans SET record=? WHERE run_id=?", raw, root.ID)
							}
						}
					case "changed-input":
						snap.Inputs = map[string]any{"count": 3}
						var raw []byte
						raw, err = json.Marshal(snap)
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=? WHERE id=?", raw, child.ID)
						}
					case "missing-source-link":
						_, err = store.db.ExecContext(ctx, "DELETE FROM run_helper_assets WHERE run_id=?", child.ID)
					}
				}
				v.joined <- err
				done <- err
			}()
			got, err := e.LookupDispatcherWorkflow(ctx, expected)
			if writer := <-done; writer != nil {
				t.Fatal("writer", writer)
			}
			if got != nil || err == nil || errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) {
				t.Fatal("unverified ordered child accepted", got, err, v.calls.Load())
			}
		})
	}
}

func TestWorkflowPublicLookupCrossesNestedOrderedReusableAdmission(t *testing.T) {
	e, store, root, expected, child, snap := workflowPublicChildFixture(t, true, true)
	leaf := &Run{Version: 1, ID: reusableChildID(child.ID, "nested", 1), OriginID: root.ID, NativePlanSHA: root.NativePlanSHA, WorkflowRef: "workflows/leaf.yml", Status: RunStatusRunning, StartedAt: root.StartedAt, Jobs: map[string]JobExecution{}}
	leafSnap := snap
	leafSnap.NativePlan = nativePlanChildBinding(snap.NativePlan)
	leafSnap.ReusableInvocation = &reusableInvocation{ParentRunID: child.ID, JobID: "nested", Iteration: 1}
	leafSnap.Metadata, _ = cloneJSONValue(snap.Metadata).(map[string]any)
	leafSnap.Metadata["iteration_logical_run_id"] = actionHash([]any{nativeString(snap.Metadata, "iteration_logical_run_id"), "nested", 1})
	if err := e.stageNativePlanOccurrence(t.Context(), *leaf, &leafSnap); err != nil {
		t.Fatal(err)
	}
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			done <- ctx.Err()
			return
		}
		err := store.Admit(ctx, child, snap)
		if err == nil {
			err = store.Admit(ctx, leaf, leafSnap)
		}
		v.joined <- err
		done <- err
	}()
	got, err := e.LookupDispatcherWorkflow(ctx, expected)
	if writer := <-done; writer != nil {
		t.Fatal("nested actual admissions", writer)
	}
	if err != nil || got == nil || got.RunID != root.ID || v.calls.Load() < 4 {
		t.Fatal("nested new members were not freshly proven", got, err, v.calls.Load())
	}
}

func TestWorkflowPublicValidationAdmission(t *testing.T) {
	for _, injury := range []string{"none", "foreign-parent", "changed-input", "foreign-source"} {
		t.Run(injury, func(t *testing.T) {
			store, root, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
			e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
			expected := workflowReadExpected(t, e, store, root, p)
			_, snap, err := store.Load(t.Context(), root.ID)
			if err != nil {
				t.Fatal(err)
			}
			validation := &Run{Version: 1, ID: randomID(), OriginID: root.ID, NativePlanSHA: root.NativePlanSHA, WorkflowRef: root.WorkflowRef, Status: RunStatusRunning, Owner: randomID(), Generation: 1, StartedAt: time.Now().UTC(), Jobs: map[string]JobExecution{}}
			snap.RequestID = ""
			snap.NativePlan = nativePlanChildBinding(snap.NativePlan)
			snap.Metadata, _ = cloneJSONValue(snap.Metadata).(map[string]any)
			snap.Metadata["native_plan_validation_of"] = root.ID
			if err = e.stageNativePlanOccurrence(t.Context(), *validation, &snap); err != nil {
				t.Fatal(err)
			}
			v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					done <- ctx.Err()
					return
				}
				err := store.Admit(context.WithValue(ctx, taskGroupValidationKey{}, root.ID), validation, snap)
				if err == nil && injury != "none" {
					switch injury {
					case "foreign-parent":
						snap.Metadata["native_plan_validation_of"] = "foreign"
					case "changed-input":
						snap.Inputs = map[string]any{"foreign": true}
					case "foreign-source":
						snap.NativePlan.Source.ID = strings.Repeat("f", 64)
					}
					var raw []byte
					raw, err = json.Marshal(snap)
					if err == nil {
						_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=? WHERE id=?", raw, validation.ID)
					}
				}
				v.joined <- err
				done <- err
			}()
			got, err := e.LookupDispatcherWorkflow(ctx, expected)
			if writer := <-done; writer != nil {
				t.Fatal("actual validation admission", writer)
			}
			if injury == "none" {
				if err != nil || got == nil || got.RunID != root.ID || v.calls.Load() < 3 {
					t.Fatal("validation member not freshly proven", got, err, v.calls.Load())
				}
			} else if got != nil || err == nil || errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) {
				t.Fatal("unverified validation member accepted", got, err, v.calls.Load())
			}
		})
	}
}

func TestWorkflowPublicLookupCrossesRepeatedReusableAdmission(t *testing.T) {
	e, store, root, expected, child, snap := workflowPublicChildFixture(t, false, false, true)
	if snap.ReusableInvocation == nil || snap.ReusableInvocation.Iteration != 2 {
		t.Fatal("not the actual repeated-child coordinate")
	}
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			done <- ctx.Err()
			return
		}
		err := store.Admit(ctx, child, snap)
		v.joined <- err
		done <- err
	}()
	got, err := e.LookupDispatcherWorkflow(ctx, expected)
	if writer := <-done; writer != nil {
		t.Fatal("actual repeat admission", writer)
	}
	if err != nil || got == nil || got.RunID != root.ID || v.calls.Load() < 3 {
		t.Fatal("repeat child not freshly proven", got, err, v.calls.Load())
	}
}
