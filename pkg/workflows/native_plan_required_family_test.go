package workflows

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestNativePlanRequiredOriginalReusableChild(t *testing.T) {
	for _, injury := range []string{"unchanged", "reparent", "delete", "delete-with-links", "foreign-child-reference"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, p, _, _ := workflowWaitFixture(t)
			expected := workflowReadExpected(t, s.executor, store, root, p)
			var child string
			if err := store.db.QueryRow("SELECT id FROM runs WHERE origin_id=? AND id<>?", root.ID, root.ID).Scan(&child); err != nil {
				t.Fatal(err)
			}
			var err error
			switch injury {
			case "reparent":
				_, err = store.db.Exec("UPDATE runs SET origin_id='foreign' WHERE id=?", child)
			case "delete":
				_, err = store.db.Exec("DELETE FROM runs WHERE id=?", child)
			case "delete-with-links":
				_, err = store.db.Exec("DELETE FROM run_helper_assets WHERE run_id=?", child)
				if err == nil {
					_, err = store.db.Exec("DELETE FROM runs WHERE id=?", child)
				}
			case "foreign-child-reference":
				_, err = store.db.Exec("UPDATE runs SET record=json_set(CAST(record AS TEXT),'$.jobs.call.child_run_id',?) WHERE id=?", strings.Repeat("f", 32), root.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			value, err := s.executor.ReadDispatcherWorkflowStatus(ctx, root.ID, expected)
			if injury == "unchanged" {
				if err != nil || value == nil {
					t.Fatal(value, err)
				}
				return
			}
			if err == nil || value != nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("required original child disappeared from fresh family proof", value, err)
			}
		})
	}
}

func TestNativePlanRequiredChildFinalLinksFence(t *testing.T) {
	for _, injury := range []string{"source-link", "record-link", "reparent", "journal"} {
		t.Run(injury, func(t *testing.T) {
			_, store, root, ctx, _, _ := sourceClosureEndpoint(t, true)
			view, err := store.newHelperIdentityFamily(ctx, root.ID, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.verifyNativePlan(ctx, root.ID, store.nativePlanVerifier(), view); err != nil {
				t.Fatal(err)
			}
			var child string
			if err = store.db.QueryRow("SELECT id FROM runs WHERE origin_id=? AND id<>?", root.ID, root.ID).Scan(&child); err != nil {
				t.Fatal(err)
			}
			switch injury {
			case "source-link":
				_, err = store.db.Exec("DELETE FROM run_helper_assets WHERE run_id=? AND asset_id=?", child, view.required.source)
			case "record-link":
				_, err = store.db.Exec("DELETE FROM run_helper_assets WHERE run_id=? AND asset_id=?", child, view.required.record)
			case "reparent":
				_, err = store.db.Exec("UPDATE runs SET origin_id='foreign' WHERE id=?", child)
			case "journal":
				_, err = store.db.Exec("UPDATE runs SET record=json_set(CAST(record AS TEXT),'$.jobs.call.child_run_id',?) WHERE id=?", strings.Repeat("f", 32), root.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			tx, err := store.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			err = view.checkRows(t.Context(), tx)
			if err == nil {
				t.Fatal("concurrent original association escaped final transaction", injury)
			}
			if injury != "journal" && errors.Is(err, errHelperObservationAdvanced) {
				t.Fatal("association loss became retryable checkpoint progress", err)
			}
		})
	}
}

func TestNativePlanRequiredReusableAdmissionDistinctions(t *testing.T) {
	for _, state := range []string{RunStatusSkipped, RunStatusCanceled, RunStatusInterrupted, RunStatusFailed, RunStatusSucceeded} {
		t.Run(state, func(t *testing.T) {
			parent := "11111111111111111111111111111111"
			binding := &NativePlanBinding{Source: &AssetBundle{ID: "source"}, Record: &AssetBundle{ID: "record"}}
			v := newNativePlanRequiredFamily(parent, binding)
			result := JobExecution{ID: "call", Status: state, Iterations: []JobIteration{{Number: 1, Status: state}}}
			run := &Run{ID: parent, WorkflowRef: "main.yml", Jobs: map[string]JobExecution{"call": result}}
			snap := Snapshot{Definitions: map[string]*Workflow{"main.yml": {Jobs: map[string]Job{"call": {Uses: "helper.yml"}}}}}
			if err := v.observe(run, snap); err != nil {
				t.Fatal(err)
			}
			count := 0
			if state == RunStatusSucceeded {
				count = 1
			}
			if len(v.children) != count {
				t.Fatal("source call or pre-admission failure fabricated/lost child obligation", state, v.children)
			}
		})
	}
	v := newNativePlanRequiredFamily("11111111111111111111111111111111", &NativePlanBinding{Source: &AssetBundle{ID: "s"}, Record: &AssetBundle{ID: "r"}})
	run := &Run{ID: v.origin, WorkflowRef: "main.yml", Jobs: map[string]JobExecution{"call": {Status: RunStatusCanceled, ChildJobs: map[string]JobExecution{"copied": {ChildRunID: strings.Repeat("f", 32)}}, Iterations: []JobIteration{{Number: 1, Status: RunStatusSucceeded}, {Number: 2, Status: RunStatusCanceled}}}}}
	snap := Snapshot{Definitions: map[string]*Workflow{"main.yml": {Jobs: map[string]Job{"call": {Uses: "helper.yml"}}}}}
	if err := v.observe(run, snap); err != nil {
		t.Fatal(err)
	}
	if len(v.children) != 1 || v.children[reusableChildID(v.origin, "call", 1)].parent != v.origin {
		t.Fatal(v.children)
	}
}

func TestNativePlanRequiredOrderedAdmissionDistinctions(t *testing.T) {
	for _, item := range []IterationItemResult{{Status: "pending"}, {Status: "interrupted", FailureClass: "canceled", Error: context.Canceled.Error()}, {Status: "interrupted", FailureClass: "timeout", Error: context.DeadlineExceeded.Error()}, {Status: "interrupted", FailureClass: "owner_loss", Error: "child completion was not committed"}, {Status: "completed"}, {Status: "waiting"}, {Status: "interrupted", Jobs: map[string]JobExecution{"actual": {Status: "running"}}}} {
		expected := item.Status == "pending" || item.Status == "interrupted" && len(item.Jobs) == 0
		if nativePlanOrderedChildNotAdmitted(item) != expected {
			t.Fatal("original ordered admission distinction changed", item)
		}
	}
}

func TestNativePlanRequiredOriginalOrderedJournals(t *testing.T) {
	for _, mode := range []string{"pre-admission", "interrupted-before-admission", "admitted", "completed-missing", "reparent"} {
		t.Run(mode, func(t *testing.T) {
			e, store, root, expected, child, snap := workflowPublicChildFixture(t, true)
			items, err := store.IterationAttempts(t.Context(), root.ID, "call")
			if err != nil || len(items) != 1 {
				t.Fatal(items, err)
			}
			item := items[0]
			if mode == "interrupted-before-admission" {
				item.Status, item.FailureClass, item.Error = "interrupted", "owner_loss", "child completion was not committed"
				item.Fingerprint = iterationResultHash(item)
				if err = store.AppendIteration(t.Context(), root.ID, "call", item); err != nil {
					t.Fatal(err)
				}
			} else if mode != "pre-admission" {
				if err = store.Admit(t.Context(), child, snap); err != nil {
					t.Fatal(err)
				}
				if mode == "completed-missing" {
					item.Status = "completed"
					item.Fingerprint = iterationResultHash(item)
					if err = store.AppendIteration(t.Context(), root.ID, "call", item); err != nil {
						t.Fatal(err)
					}
					if _, err = store.db.Exec("DELETE FROM run_helper_assets WHERE run_id=?", child.ID); err == nil {
						_, err = store.db.Exec("DELETE FROM runs WHERE id=?", child.ID)
					}
				} else if mode == "reparent" {
					_, err = store.db.Exec("UPDATE runs SET origin_id='foreign' WHERE id=?", child.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			value, err := e.LookupDispatcherWorkflow(ctx, expected)
			if mode == "completed-missing" || mode == "reparent" {
				if value != nil || err == nil || errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("independent actual ordered journal lost its required child", value, err)
				}
			} else if value == nil || err != nil {
				t.Fatal("pre-admission or original ordered member refused", value, err)
			}
		})
	}
}

func TestNativePlanRequiredValidationAndRepeatLinks(t *testing.T) {
	for _, family := range []string{"validation", "repeat"} {
		for _, reparent := range []bool{false, true} {
			t.Run(family+fmt.Sprint(reparent), func(t *testing.T) {
				var e *Executor
				var store *SQLiteStore
				var root, child *Run
				var expected DispatchWorkflowReadExpected
				var snap Snapshot
				if family == "repeat" {
					e, store, root, expected, child, snap = workflowPublicChildFixture(t, false, false, true)
				} else {
					var p DispatchProvenance
					store, root, p = workflowResultStore(t, "complete: {value: '${{ false }}'}")
					e = store.currentNativePlanVerifier().(executorPlanVerifier).executor
					expected = workflowReadExpected(t, e, store, root, p)
					var err error
					_, snap, err = store.Load(t.Context(), root.ID)
					if err != nil {
						t.Fatal(err)
					}
					child = &Run{Version: 1, ID: randomID(), OriginID: root.ID, NativePlanSHA: root.NativePlanSHA, WorkflowRef: root.WorkflowRef, Status: RunStatusRunning, Owner: randomID(), Generation: 1, StartedAt: time.Now().UTC(), Jobs: map[string]JobExecution{}}
					snap.RequestID = ""
					snap.NativePlan = nativePlanChildBinding(snap.NativePlan)
					snap.Metadata, _ = cloneJSONValue(snap.Metadata).(map[string]any)
					snap.Metadata["native_plan_validation_of"] = root.ID
					if err = e.stageNativePlanOccurrence(t.Context(), *child, &snap); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.Admit(context.WithValue(t.Context(), taskGroupValidationKey{}, root.ID), child, snap); err != nil {
					t.Fatal(err)
				}
				if reparent {
					if _, err := store.db.Exec("UPDATE runs SET origin_id='foreign' WHERE id=?", child.ID); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				value, err := e.LookupDispatcherWorkflow(ctx, expected)
				if reparent {
					if err == nil || value != nil {
						t.Fatal("actual independent admission links lost original member", value, err)
					}
				} else if err != nil || value == nil {
					t.Fatal(value, err)
				}
			})
		}
	}
}

func TestNativePlanRequiredConcurrentAssociationLoss(t *testing.T) {
	for _, injury := range []string{"source-link", "reparent"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, p, _, _ := workflowWaitFixture(t)
			expected := workflowReadExpected(t, s.executor, store, root, p)
			var child string
			if err := store.db.QueryRow("SELECT id FROM runs WHERE origin_id=? AND id<>?", root.ID, root.ID).Scan(&child); err != nil {
				t.Fatal(err)
			}
			_, snap, err := store.Load(t.Context(), root.ID)
			if err != nil {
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
				var err error
				if injury == "source-link" {
					_, err = store.db.ExecContext(ctx, "DELETE FROM run_helper_assets WHERE run_id=? AND asset_id=?", child, snap.NativePlan.Source.ID)
				} else {
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET origin_id='foreign' WHERE id=?", child)
				}
				v.joined <- err
				done <- err
			}()
			value, err := s.executor.LookupDispatcherWorkflow(ctx, expected)
			if writer := <-done; writer != nil {
				t.Fatal("classification retained transaction across verifier callback", writer)
			}
			if value != nil || err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("concurrent association loss escaped original full family fence", value, err)
			}
		})
	}
}
