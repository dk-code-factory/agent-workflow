package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

type verifiedReadEngine struct {
	*boundExecutionEngine
	members []string
	denyID  string
}

func (p *verifiedReadEngine) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	p.members = append(p.members, run.ID)
	if run.ID == p.denyID {
		return nativePlanInvalid()
	}
	return p.boundExecutionEngine.VerifyNativePlan(ctx, capture, raw, run, snap)
}
func verifiedReadFixture(t *testing.T) (*Executor, *SQLiteStore, *verifiedReadEngine, *boundCommandBoundary, *Run) {
	t.Helper()
	e, store, engine, boundary, req := boundExecutionFixture(t)
	counted := &verifiedReadEngine{boundExecutionEngine: engine}
	e.Agents = counted
	run, err := e.Run(t.Context(), req)
	if err != nil || run.Status != RunStatusSucceeded || boundary.calls != 1 {
		t.Fatal(run, err, boundary.calls)
	}
	counted.members = nil
	return e, store, counted, boundary, run
}
func TestNativeVerifiedReadChecksOneFreshCompleteFamily(t *testing.T) {
	e, store, engine, effects, root := verifiedReadFixture(t)
	run, snap, err := e.ReadVerifiedRun(t.Context(), root.ID)
	if err != nil || run.ID != root.ID || run.Status != root.Status || snap.NativePlan == nil {
		t.Fatal(run, err)
	}
	if len(engine.members) != 2 {
		t.Fatal("read did not verify the complete two-member family once", engine.members)
	}
	first := append([]string(nil), engine.members...)
	// Caller edits cannot alter a later read or replace its fresh verification.
	run.Status = "CALLER_EDIT"
	snap.Metadata["origin_run_id"] = "CALLER_EDIT"
	again, _, err := e.ReadVerifiedRun(t.Context(), root.ID)
	if err != nil || again.Status != root.Status || len(engine.members) != 4 {
		t.Fatal(again, err, engine.members)
	}
	for i := range first {
		if first[i] != engine.members[i+2] {
			t.Fatal("subsequent read skipped a family member", engine.members)
		}
	}
	if _, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", first[1]); err != nil {
		t.Fatal(err)
	}
	if _, _, err = e.ReadVerifiedRun(t.Context(), root.ID); err == nil {
		t.Fatal("changed sibling owner was accepted after prior read")
	}
	if effects.calls != 1 {
		t.Fatal("observation dispatched work", effects.calls)
	}
}
func TestNativeVerifiedReadPreservesInstalledAndCurrentPolicy(t *testing.T) {
	for _, deny := range []string{"installed", "current"} {
		t.Run(deny, func(t *testing.T) {
			e, _, installed, effects, root := verifiedReadFixture(t)
			current := &verifiedReadEngine{boundExecutionEngine: &boundExecutionEngine{source: installed.source}}
			e.Agents = current
			if deny == "installed" {
				installed.denied = true
			} else {
				current.denied = true
			}
			if _, _, err := e.ReadVerifiedRun(t.Context(), root.ID); err == nil {
				t.Fatal("changed " + deny + " policy was accepted")
			}
			if len(installed.members) == 0 {
				t.Fatal("installed policy skipped")
			}
			if deny == "current" && len(current.members) == 0 {
				t.Fatal("current engine skipped")
			}
			if effects.calls != 1 {
				t.Fatal("rejected observation dispatched work", effects.calls)
			}
		})
	}
}

func TestNativeVerifiedReadNeverPublishesAnIncompleteFamilyPass(t *testing.T) {
	e, _, engine, effects, root := verifiedReadFixture(t)
	engine.denyID = reusableChildID(root.ID, "call", 1)
	run, snap, err := e.ReadVerifiedRun(t.Context(), root.ID)
	if err == nil || run != nil || snap.NativePlan != nil || len(engine.members) != 2 {
		t.Fatal("partial family observation escaped verification", run, err, engine.members)
	}
	if effects.calls != 1 {
		t.Fatal("failed family observation dispatched work", effects.calls)
	}
}

func TestNativeVerifiedReadDoesNotAuthorizeFollowingMutation(t *testing.T) {
	e, store, engine, effects, root := verifiedReadFixture(t)
	run, _, err := e.ReadVerifiedRun(t.Context(), root.ID)
	if err != nil {
		t.Fatal(err)
	}
	var before, after []byte
	if err = store.db.QueryRow("SELECT record FROM runs WHERE id=?", root.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	engine.denied = true
	if err = store.Claim(t.Context(), run, RunStatusSucceeded); err == nil || err.Error() != nativePlanInvalid().Error() {
		t.Fatal("mutation did not require fresh current policy after observation", err)
	}
	if err = store.db.QueryRow("SELECT record FROM runs WHERE id=?", root.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || effects.calls != 1 {
		t.Fatal("refused mutation changed retained work", effects.calls)
	}
}
func TestNativeVerifiedReadDoesNotReuseHistoricalOrCanceledProof(t *testing.T) {
	e, store, engine, effects, root, _ := completedHistoryPolicyFixture(t, true)
	if _, _, err := store.Load(t.Context(), root.ID); err != nil || engine.histories == 0 {
		t.Fatal("historical fixture unavailable", err)
	}
	if _, _, err := e.ReadVerifiedRun(t.Context(), root.ID); err == nil {
		t.Fatal("historical read authorized current controller observation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := e.ReadVerifiedRun(ctx, root.ID); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled observation did not retain cancellation", err)
	}
	if effects.calls != 1 {
		t.Fatal("rejected observation dispatched work", effects.calls)
	}
}
