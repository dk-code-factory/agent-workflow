package workflows

import "testing"

func TestNativePlanReferencesFollowCurrentFamilyLinks(t *testing.T) {
	f := nativeRetentionFixture(t)
	check := func(origin string, want bool) {
		t.Helper()
		var marker bool
		err := nativePlanReadOnly(t, f.store, func() (err error) {
			marker, err = f.store.hasNativePlanReferences(t.Context(), origin)
			return err
		})
		if err != nil || marker != want {
			t.Fatal("wrong current reference classification", origin, marker, want, err)
		}
	}
	check(f.root.ID, true)
	other := &Run{ID: randomID(), Version: 1, Status: RunStatusSucceeded}
	if err := f.store.Admit(t.Context(), other, Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": other.ID}}); err != nil {
		t.Fatal(err)
	}
	check(other.ID, false)
	if _, err := f.store.db.Exec("DELETE FROM run_helper_assets"); err != nil {
		t.Fatal(err)
	}
	check(f.root.ID, false)
	bundle := f.snap.NativePlan.Record
	if _, err := f.store.db.Exec("INSERT INTO run_helper_assets VALUES(?,?,?)", other.ID, bundle.OriginID, bundle.ID); err != nil {
		t.Fatal(err)
	}
	check(other.ID, true)
	check(f.root.ID, false)
	if _, err := f.store.db.Exec("UPDATE runs SET origin_id=? WHERE id=?", f.root.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	check(f.root.ID, true)
	if _, err := f.store.db.Exec("DELETE FROM run_helper_assets WHERE run_id=?", other.ID); err != nil {
		t.Fatal(err)
	}
	check(f.root.ID, false)
}
