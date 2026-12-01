package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestNativePlanHeaderCacheReadsCurrentFamilyMembership(t *testing.T) {
	for _, variant := range []string{"new-sibling", "moved-sibling"} {
		t.Run(variant, func(t *testing.T) {
			store := taskStateStore(t)
			root, ctx := taskStateRun(t, store, "original")
			if _, err := store.checkpointTaskGroup(ctx, root.ID); err != nil {
				t.Fatal(err)
			}
			child := &Run{ID: randomID(), Version: 1, Status: RunStatusSucceeded}
			origin := root.ID
			if variant == "moved-sibling" {
				origin = child.ID
			}
			if err := store.Admit(ctx, child, Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": origin}}); err != nil {
				t.Fatal(err)
			}
			if variant == "moved-sibling" {
				if bound, err := store.nativePlanFamilyHasMarkers(ctx, child.ID); err != nil || bound {
					t.Fatal("failed to warm the independent ordinary family", bound, err)
				}
			}
			var record []byte
			if err := store.db.QueryRowContext(ctx, "SELECT record FROM runs WHERE id=?", child.ID).Scan(&record); err != nil {
				t.Fatal(err)
			}
			record = append(append(record[:len(record)-1], ','), []byte(`"native_plan_owner":null}`)...)
			if _, err := store.db.ExecContext(ctx, "UPDATE runs SET record=?,origin_id=? WHERE id=?", record, root.ID, child.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.checkpointTaskGroup(ctx, root.ID); err == nil {
				t.Fatal("warm root classification hid current family membership", variant)
			}
		})
	}
}

func TestNativePlanHeaderCacheRechecksIndependentReferences(t *testing.T) {
	f := nativeRetentionFixture(t)
	f.store.configureNativePlanVerifier(f.engine)
	for _, id := range []string{f.root.ID, f.child.ID} {
		run, snap, _, err := f.store.loadNativePlanCheckpoint(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		run.NativePlanSHA, snap.NativePlan, snap.Version = "", nil, 1
		run.Outputs = map[string]any{"padding": strings.Repeat("x", 1<<20)}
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
	if _, err := f.store.db.Exec("DELETE FROM run_helper_assets"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err != nil {
		t.Fatal("could not warm a marker/reference-free legacy checkpoint", err)
	}
	// Add independent evidence without changing either cached checkpoint. The
	// original owned bundles and complete source record remain genuine.
	tx, err := f.store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := f.store.linkNativePlan(t.Context(), tx, f.root, f.snap); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if bound, err := f.store.nativePlanFamilyHasMarkers(t.Context(), f.root.ID); err != nil || bound {
		t.Fatal("reference insertion unexpectedly changed checkpoint markers", bound, err)
	}
	if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err == nil {
		t.Fatal("cached legacy headers hid newly retained independent evidence")
	}
}

func TestNativePlanHeaderCacheRechecksBoundVerification(t *testing.T) {
	f := nativeRetentionFixture(t)
	f.store.configureNativePlanVerifier(f.engine)
	if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err != nil {
		t.Fatal(err)
	}
	before := len(f.engine.calls)
	f.engine.deny = true
	if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err == nil || len(f.engine.calls) <= before {
		t.Fatal("cached marker reused a previous engine verification", err, f.engine.calls)
	}
}

func TestNativePlanHeaderCacheRetainsOnlyBoundedClassifications(t *testing.T) {
	var cache nativePlanHeaderCache
	record, snapshot := []byte(`{}`), []byte(`{"version":1}`)
	for n := 0; n <= maxNativePlanHeaderCacheEntries; n++ {
		if marker, err := cache.classify(t.Context(), strconv.Itoa(n), record, snapshot); err != nil || marker {
			t.Fatal("ordinary row was restricted by cache capacity", n, marker, err)
		}
		if len(cache.entries) > maxNativePlanHeaderCacheEntries {
			t.Fatal("header cache exceeded its fixed entry bound", len(cache.entries))
		}
	}
	// Evicted classifications still decode normally; family size is not an
	// admission limit, and cached identical bytes must still honor cancellation.
	if marker, err := cache.classify(t.Context(), "0", record, snapshot); err != nil || marker {
		t.Fatal("eviction changed ordinary classification", marker, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cache.classify(ctx, "0", record, snapshot); !errors.Is(err, context.Canceled) {
		t.Fatal("warm header classification ignored cancellation", err)
	}
}

func TestNativePlanHeaderCacheSplitMutationKeepsIndependentMarkers(t *testing.T) {
	for _, variant := range []string{"record-only", "snapshot-only"} {
		t.Run(variant, func(t *testing.T) {
			var cache nativePlanHeaderCache
			record, snapshot := []byte(`{"native_plan_owner":null}`), []byte(`{"version":1,"native_plan":null}`)
			if marker, err := cache.classify(t.Context(), "row", record, snapshot); err != nil || !marker {
				t.Fatal("failed to warm both marker components", marker, err)
			}
			if variant == "record-only" {
				record = []byte(`{"status":"succeeded"}`)
			} else {
				snapshot = []byte(`{"version":"ordinary"}`)
			}
			if marker, err := cache.classify(t.Context(), "row", record, snapshot); err != nil || !marker {
				t.Fatal("changed component erased the unchanged component's marker", marker, err)
			}
			if variant == "record-only" {
				snapshot = []byte(`{"version":1}`)
			} else {
				record = []byte(`{}`)
			}
			if marker, err := cache.classify(t.Context(), "row", record, snapshot); err != nil || marker {
				t.Fatal("cleared markers survived independent byte invalidation", marker, err)
			}
		})
	}
}

func TestNativePlanHeaderCacheSplitErrorsDoNotCommitPartialResults(t *testing.T) {
	for _, variant := range []string{"invalid-record-marked-snapshot", "marked-record-invalid-snapshot", "both-invalid"} {
		t.Run(variant, func(t *testing.T) {
			var cache nativePlanHeaderCache
			if marker, err := cache.classify(t.Context(), "row", []byte(`{}`), []byte(`{"version":1}`)); err != nil || marker {
				t.Fatal("failed to warm ordinary components", marker, err)
			}
			record, snapshot := []byte(`{`), []byte(`{`)
			if variant == "invalid-record-marked-snapshot" {
				snapshot = []byte(`{"native_plan":null}`)
			} else if variant == "marked-record-invalid-snapshot" {
				record = []byte(`{"native_plan_sha":null}`)
			}
			if marker, err := cache.classify(t.Context(), "row", record, snapshot); err == nil || err.Error() != "invalid_retained_native_plan" || marker {
				t.Fatal("a marker or cached half bypassed record-first JSON validation", marker, err)
			}
			if marker, err := cache.classify(t.Context(), "row", []byte(`{}`), []byte(`{"version":1}`)); err != nil || marker {
				t.Fatal("invalid attempt poisoned the prior valid classification", marker, err)
			}
		})
	}
}
