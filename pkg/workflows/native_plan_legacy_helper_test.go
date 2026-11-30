package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestNativePlanLegacyHelperCacheDoesNotMaterializeSiblingPayload(t *testing.T) {
	store := taskStateStore(t)
	run, ctx := taskStateRun(t, store, "original")
	if group, err := store.checkpointTaskGroup(ctx, run.ID); err != nil || group != "original" {
		t.Fatal("failed to warm the actual helper checkpoint cache", group, err)
	}
	child := &Run{ID: reusableChildID(run.ID, "sibling", 1), Version: 1, Status: RunStatusSucceeded}
	if err := store.Admit(ctx, child, Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": run.ID}}); err != nil {
		t.Fatal(err)
	}
	// This syntactically valid ordinary payload cannot be decoded as a Workflow
	// graph. The helper needs only the unchanged root's cached task group;
	// historical behavior never materialized unrelated sibling definitions.
	sibling := `{"version":1,"definitions":false,"metadata":{"native_plan":null,"native_plan_owner":"business","agents":{},"skills":{},"text":{}}}`
	if _, err := store.db.ExecContext(ctx, "UPDATE runs SET snapshot=? WHERE id=?", []byte(sibling), child.ID); err != nil {
		t.Fatal(err)
	}
	if group, err := store.checkpointTaskGroup(ctx, run.ID); err != nil || group != "original" {
		t.Fatal("ordinary helper hit materialized sibling workflow payload", group, err)
	}
	if _, _, err := store.Load(ctx, child.ID); err == nil {
		t.Fatal("header classification incorrectly validated the sibling payload")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.checkpointTaskGroup(cancelled, run.ID); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled ordinary helper hit lost cancellation", err)
	}
}

func TestNativePlanLegacyHelperCacheCannotHideFamilyEvidence(t *testing.T) {
	for _, variant := range []string{"owner-empty", "owner-null", "owner-folded", "owner-escaped", "owner-duplicate", "sha-empty", "sha-null", "plan-null", "plan-folded", "plan-escaped", "plan-duplicate", "bound-version", "malformed"} {
		t.Run(variant, func(t *testing.T) {
			store := taskStateStore(t)
			run, ctx := taskStateRun(t, store, "original")
			if _, err := store.checkpointTaskGroup(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			child := &Run{ID: reusableChildID(run.ID, "sibling", 1), Version: 1, Status: RunStatusSucceeded}
			if err := store.Admit(ctx, child, Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": run.ID}}); err != nil {
				t.Fatal(err)
			}
			// Warm both rows before changing either header. An unchanged root
			// cache hit must still classify fresh bytes from the sibling.
			if _, err := store.checkpointTaskGroup(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			var record, snapshot []byte
			if err := store.db.QueryRowContext(ctx, "SELECT record,snapshot FROM runs WHERE id=?", child.ID).Scan(&record, &snapshot); err != nil {
				t.Fatal(err)
			}
			field := ""
			switch variant {
			case "owner-empty":
				field = `"native_plan_owner":""`
			case "owner-null":
				field = `"native_plan_owner":null`
			case "owner-folded":
				field = `"NATIVE_PLAN_OWNER":null`
			case "owner-escaped":
				field = `"\u006eative_plan_owner":null`
			case "owner-duplicate":
				field = `"native_plan_owner":"","native_plan_owner":null`
			case "sha-empty":
				field = `"native_plan_sha":""`
			case "sha-null":
				field = `"native_plan_sha":null`
			case "plan-null":
				snapshot = []byte(`{"version":1,"native_plan":null}`)
			case "plan-folded":
				snapshot = []byte(`{"version":1,"NATIVE_PLAN":null}`)
			case "plan-escaped":
				snapshot = []byte(`{"version":1,"\u006eative_plan":null}`)
			case "plan-duplicate":
				snapshot = []byte(`{"version":1,"native_plan":{},"native_plan":null}`)
			case "bound-version":
				snapshot = []byte(`{"version":2}`)
			case "malformed":
				snapshot = []byte(`{`)
			}
			if field != "" {
				record = append(append(record[:len(record)-1], ','), []byte(field+"}")...)
			}
			if _, err := store.db.ExecContext(ctx, "UPDATE runs SET record=?,snapshot=? WHERE id=?", record, snapshot, child.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.checkpointTaskGroup(ctx, run.ID); err == nil {
				t.Fatal("warm ordinary cache hid bound or malformed family evidence", variant)
			}
		})
	}
}

func TestNativePlanLegacyHelperCacheCannotHideStrippedBoundReferences(t *testing.T) {
	f := nativeRetentionFixture(t)
	f.store.configureNativePlanVerifier(f.engine)
	if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{f.root.ID, f.child.ID} {
		run, snap, _, err := f.store.loadNativePlanCheckpoint(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		run.NativePlanSHA, snap.NativePlan, snap.Version = "", nil, 1
		record, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.db.Exec("UPDATE runs SET record=?,snapshot=? WHERE id=?", record, snapshot, id); err != nil {
			t.Fatal(err)
		}
	}
	if bound, err := f.store.nativePlanFamilyHasMarkers(t.Context(), f.root.ID); err != nil || bound {
		t.Fatal("fixture did not remove every checkpoint marker", bound, err)
	}
	if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err == nil {
		t.Fatal("independent retained source references did not block stripped family")
	}
}
