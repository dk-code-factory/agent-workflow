package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// The barrier joins an actual fenced Save after the first installed proof and
// before the public read's final SQL fence. It supplies no runtime outcomes.
func workflowPublicNeedsAttentionObservation(t *testing.T, method string, noDeadline bool) {
	t.Helper()
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
	expected := workflowReadExpected(t, e, store, run, p)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run.Status = RunStatusRunning
	if err := store.Claim(ctx, run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	generation := run.Generation
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	done := make(chan error, 1)
	go func() {
		var err error
		select {
		case <-v.ready:
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err == nil {
			stopped := *run
			stopped.Status, stopped.Error, stopped.FinishedAt = RunStatusNeedsAttention, "original source-control recovery outcome", time.Now().UTC()
			err = store.Save(fenceContext(ctx, run), &stopped)
			if err == nil && (stopped.Owner != "" || stopped.Generation != generation || stopped.Status != RunStatusNeedsAttention) {
				err = fmt.Errorf("Save did not release original owner at same generation")
			}
		}
		v.joined <- err
		done <- err
	}()
	read := func(readCtx context.Context) (any, error) {
		switch method {
		case "lookup":
			return e.LookupDispatcherWorkflow(readCtx, expected)
		case "status":
			return e.ReadDispatcherWorkflowStatus(readCtx, run.ID, expected)
		case "result":
			return e.ReadDispatcherWorkflowResult(readCtx, run.ID, expected)
		default:
			return nil, fmt.Errorf("unknown finite read method")
		}
	}
	readCtx := ctx
	if noDeadline {
		readCtx = context.WithoutCancel(ctx)
	}
	got, err := read(readCtx)
	if writer := <-done; writer != nil {
		t.Fatal("actual fenced needs_attention Save", writer)
	}
	proofCalls := v.calls.Load()
	fresh, freshErr := read(ctx)
	if freshErr != nil {
		t.Fatal("independent fresh posttransition read", freshErr)
	}
	var projection *DispatchProjection
	switch value := fresh.(type) {
	case *DispatchProjection:
		projection = value
	case *DispatchWorkflowStatus:
		if value.Terminal || value.Succeeded || value.PlanIdentity != expected.PlanIdentity {
			t.Fatal("needs_attention became terminal/succeeded", value)
		}
		projection = value.Workflow
	case *DispatchWorkflowResult:
		if value.Terminal || value.Succeeded || value.Ready || value.Outputs != nil || value.PlanIdentity != expected.PlanIdentity {
			t.Fatal("needs_attention granted output/readiness", value)
		}
		projection = value.Workflow
	}
	if projection == nil || projection.Status != RunStatusNeedsAttention || projection.RunID != run.ID || !reflect.DeepEqual(projection.Provenance, p) || projection.Package.Digest != expected.PackageDigest || projection.Package.Workflow != expected.Entry {
		t.Fatal("fresh original source association", projection)
	}
	if noDeadline {
		// A typed nil pointer inside any is not an observable projection.
		if !errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) || !reflect.ValueOf(got).IsNil() || proofCalls != 1 {
			t.Fatal("no-deadline read retried/returned data", got, err, proofCalls)
		}
	} else {
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(fresh)
		if err != nil || !reflect.DeepEqual(a, b) || proofCalls < 2 {
			t.Fatalf("original needs_attention Save was not re-proved: got=%v err=%v proofCalls=%d; independent fresh read succeeded", got, err, proofCalls)
		}
	}
	for _, table := range []string{"attempts", "action_attempts", "workers", "messages"} {
		var count int
		if x := store.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); x != nil || count != 0 {
			t.Fatal("read executed work", table, count, x)
		}
	}
	if e.Boundary.(*boundCommandBoundary).calls != 0 {
		t.Fatal("read executed command")
	}
}
func TestWorkflowPublicLookupAcceptsFreshProofAfterOriginalNeedsAttention(t *testing.T) {
	workflowPublicNeedsAttentionObservation(t, "lookup", false)
}
func TestWorkflowPublicStatusAcceptsFreshProofAfterOriginalNeedsAttention(t *testing.T) {
	workflowPublicNeedsAttentionObservation(t, "status", false)
}
func TestWorkflowPublicResultAcceptsFreshProofAfterOriginalNeedsAttention(t *testing.T) {
	workflowPublicNeedsAttentionObservation(t, "result", false)
}
func TestWorkflowPublicNeedsAttentionNoDeadlineKeepsSingleRefusal(t *testing.T) {
	workflowPublicNeedsAttentionObservation(t, "lookup", true)
}

func TestWorkflowPublicNeedsAttentionDoesNotRetryChangedAuthority(t *testing.T) {
	for _, injury := range []string{"source-link", "snapshot", "admission", "policy", "cancel", "owner-replacement", "generation", "origin"} {
		t.Run(injury, func(t *testing.T) {
			store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
			e := store.currentNativePlanVerifier().(executorPlanVerifier).executor
			expected := workflowReadExpected(t, e, store, run, p)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			run.Status = RunStatusRunning
			if err := store.Claim(ctx, run, RunStatusQueued); err != nil {
				t.Fatal(err)
			}
			v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			done := make(chan error, 1)
			go func() {
				var err error
				select {
				case <-v.ready:
				case <-ctx.Done():
					err = ctx.Err()
				}
				if err == nil {
					stopped := *run
					stopped.Status = RunStatusNeedsAttention
					stopped.Error = "original failure"
					stopped.FinishedAt = time.Now().UTC()
					err = store.Save(fenceContext(ctx, run), &stopped)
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
						case "owner-replacement", "generation", "origin":
							if injury == "owner-replacement" {
								stopped.Owner = "foreign-owner"
							}
							if injury == "generation" {
								stopped.Generation++
							}
							if injury == "origin" {
								stopped.OriginID = randomID()
							}
							raw, x := marshalRunRecord(&stopped)
							err = x
							if err == nil {
								_, err = store.db.ExecContext(ctx, "UPDATE runs SET owner=?,generation=?,origin_id=?,record=? WHERE id=?", stopped.Owner, stopped.Generation, stopped.OriginID, raw, stopped.ID)
							}
						}
					}
				}
				v.joined <- err
				done <- err
			}()
			got, err := e.LookupDispatcherWorkflow(ctx, expected)
			if writer := <-done; writer != nil {
				t.Fatal("actual writer/injury", writer)
			}
			if got != nil || err == nil || errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) {
				t.Fatal("changed authority accepted or only retried", got, err, v.calls.Load())
			}
		})
	}
}
