package workflows

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func headerReadFixture(t *testing.T) (*SQLiteStore, string) {
	t.Helper()
	store := taskStateStore(t)
	origin := randomID()
	record := []byte(`{"padding":"` + strings.Repeat("x", 1<<20) + `"}`)
	if _, err := store.db.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", origin, "succeeded", record, []byte(`{"version":1}`), "", origin); err != nil {
		t.Fatal(err)
	}
	warmHeaderReads(t, store, origin)
	return store, origin
}

func warmHeaderReads(t *testing.T, store *SQLiteStore, origin string) {
	t.Helper()
	for range 3 {
		if marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin); err != nil || marker {
			t.Fatal("could not read an ordinary family", marker, err)
		}
	}
}

func TestNativePlanHeaderReadsObserveWrites(t *testing.T) {
	for _, change := range []string{"local-record", "external-record", "snapshot", "new-sibling", "moved-sibling", "replace", "renamed-id", "trigger", "malformed-record", "malformed-snapshot", "temporary-view", "temporary-view-uppercase", "temporary-view-mixed-case", "main-view", "temporary-view-version-reset", "main-view-version-reset"} {
		t.Run(change, func(t *testing.T) {
			store, origin := headerReadFixture(t)
			db := store.db
			if change == "external-record" {
				other, err := OpenSQLite(store.Dir)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				db = other.db
			}
			var err error
			var schema, tempSchema int
			if err := db.QueryRow("PRAGMA main.schema_version").Scan(&schema); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow("PRAGMA temp.schema_version").Scan(&tempSchema); err != nil {
				t.Fatal(err)
			}
			switch strings.TrimSuffix(change, "-version-reset") {
			case "local-record", "external-record":
				_, err = db.Exec("UPDATE runs SET record=? WHERE id=?", []byte(`{"native_plan_owner":null}`), origin)
			case "snapshot":
				_, err = db.Exec("UPDATE runs SET snapshot=? WHERE id=?", []byte(`{"native_plan":null}`), origin)
			case "new-sibling", "moved-sibling":
				child := randomID()
				family := origin
				if change == "moved-sibling" {
					family = child
				}
				_, err = db.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", child, "succeeded", []byte(`{"native_plan_sha":null}`), []byte(`{}`), "", family)
				if err == nil && change == "moved-sibling" {
					_, err = db.Exec("UPDATE runs SET origin_id=? WHERE id=?", origin, child)
				}
			case "replace":
				_, err = db.Exec("INSERT OR REPLACE INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", origin, "succeeded", []byte(`{"native_plan_sha":null}`), []byte(`{}`), "", origin)
			case "renamed-id":
				_, err = db.Exec("UPDATE runs SET id=?,record=? WHERE id=?", randomID(), []byte(`{"native_plan_sha":null}`), origin)
			case "trigger":
				_, err = db.Exec(`CREATE TRIGGER change_checkpoint AFTER INSERT ON events BEGIN UPDATE runs SET record='{"native_plan_sha":null}' WHERE id=NEW.run_id; END`)
				if err == nil {
					warmHeaderReads(t, store, origin)
					_, err = db.Exec("INSERT INTO events(run_id,time,type) VALUES(?,?,?)", origin, "", "fixture")
				}
			case "malformed-record":
				_, err = db.Exec("UPDATE runs SET record=? WHERE id=?", []byte(`{`), origin)
			case "malformed-snapshot":
				_, err = db.Exec("UPDATE runs SET snapshot=? WHERE id=?", []byte(`{`), origin)
			case "temporary-view":
				_, err = db.Exec(`CREATE TEMP VIEW runs AS SELECT id,origin_id,'{"native_plan_sha":null}' AS record,snapshot FROM main.runs`)
			case "temporary-view-uppercase":
				_, err = db.Exec(`CREATE TEMP VIEW RUNS AS SELECT id,origin_id,'{"native_plan_sha":null}' AS record,snapshot FROM main.runs`)
			case "temporary-view-mixed-case":
				_, err = db.Exec(`CREATE TEMP VIEW RuNs AS SELECT id,origin_id,'{' AS record,snapshot FROM main.runs`)
			case "main-view":
				_, err = db.Exec(`ALTER TABLE runs RENAME TO stored_runs; CREATE VIEW runs AS SELECT id,origin_id,'{"native_plan_sha":null}' AS record,snapshot FROM stored_runs`)
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(change, "-version-reset") {
				if _, err := db.Exec(fmt.Sprintf("PRAGMA main.schema_version=%d; PRAGMA temp.schema_version=%d", schema, tempSchema)); err != nil {
					t.Fatal(err)
				}
			}
			marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin)
			if strings.HasPrefix(change, "malformed-") || change == "temporary-view-mixed-case" {
				if err == nil {
					t.Fatal("unchanged metadata hid malformed checkpoint JSON")
				}
			} else if err != nil || !marker {
				t.Fatal("unchanged generation/owner hid a newly reserved marker", marker, err)
			}
		})
	}
}

func TestNativePlanHeaderReadsKeepUnchangedSiblings(t *testing.T) {
	store, origin := headerReadFixture(t)
	if _, err := store.db.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", "sibling", "succeeded", []byte(`{}`), []byte(`{"version":1}`), "", origin); err != nil {
		t.Fatal(err)
	}
	warmHeaderReads(t, store, origin)
	for _, write := range []string{"event", "checkpoint", "rolled-back-checkpoint"} {
		t.Run(write, func(t *testing.T) {
			var err error
			switch write {
			case "event":
				_, err = store.db.Exec("INSERT INTO events(run_id,time,type) VALUES(?,?,?)", origin, "", "fixture")
			case "checkpoint":
				_, err = store.db.Exec("UPDATE runs SET record=? WHERE id='sibling'", []byte(`{"changed":true}`))
			case "rolled-back-checkpoint":
				_, err = store.db.Exec(`BEGIN; UPDATE runs SET record='{"native_plan_sha":null}' WHERE id='sibling'; ROLLBACK`)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, found := store.nativePlanReads.entries[sha256.Sum256([]byte(origin))]; !found {
				t.Fatal("unrelated write invalidated an unchanged sibling")
			}
			warmHeaderReads(t, store, origin)
			if len(store.nativePlanReads.entries) != 2 {
				t.Fatal("did not retain both ordinary row classifications")
			}
		})
	}
}

func TestNativePlanHeaderReadsRecheckRolledBackDelete(t *testing.T) {
	store, origin := headerReadFixture(t)
	if _, err := store.db.Exec("BEGIN; DELETE FROM runs WHERE id=?; ROLLBACK", origin); err != nil {
		t.Fatal(err)
	}
	warmHeaderReads(t, store, origin)
	if _, err := store.db.Exec("UPDATE runs SET record=? WHERE id=?", []byte(`{"native_plan_sha":null}`), origin); err != nil {
		t.Fatal(err)
	}
	if marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin); err != nil || !marker {
		t.Fatal("rolled-back deletion hid a later checkpoint mutation", marker, err)
	}
}

func TestNativePlanHeaderReadsFallbackForReorderedColumns(t *testing.T) {
	for _, padding := range []string{"padding TEXT", "padding TEXT GENERATED ALWAYS AS ('different') STORED", "padding TEXT GENERATED ALWAYS AS ('different') VIRTUAL"} {
		t.Run(padding, func(t *testing.T) {
			store := taskStateStore(t)
			// Generated columns can be omitted and renumbered by table_info. Hooks
			// use the physical column order, which must still identify the run ID.
			if _, err := store.db.Exec(`PRAGMA foreign_keys=OFF; ALTER TABLE runs RENAME TO original_runs;
    CREATE TABLE runs(` + padding + `, id TEXT PRIMARY KEY, origin_id TEXT, record BLOB, snapshot BLOB)`); err != nil {
				t.Fatal(err)
			}
			origin := randomID()
			if _, err := store.db.Exec("INSERT INTO runs(id,origin_id,record,snapshot) VALUES(?,?,?,?)", origin, origin, []byte(`{"padding":"`+strings.Repeat("x", 1<<20)+`"}`), []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			warmHeaderReads(t, store, origin)
			if _, err := store.db.Exec("UPDATE runs SET record=? WHERE id=?", []byte(`{"native_plan_sha":null}`), origin); err != nil {
				t.Fatal(err)
			}
			if marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin); err != nil || !marker {
				t.Fatal("reordered schema reused a classification for the wrong column", marker, err)
			}
		})
	}
}

func TestNativePlanHeaderReadsCannotShadowRevision(t *testing.T) {
	for _, schema := range []string{"main", "temp"} {
		t.Run(schema, func(t *testing.T) {
			store, origin := headerReadFixture(t)
			if _, err := store.db.Exec("CREATE TABLE " + schema + ".pragma_data_version(data_version); INSERT INTO " + schema + ".pragma_data_version VALUES(99)"); err != nil {
				t.Fatal(err)
			}
			warmHeaderReads(t, store, origin)
			other, err := OpenSQLite(store.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if _, err := other.db.Exec("UPDATE runs SET record=? WHERE id=?", []byte(`{"native_plan_owner":null}`), origin); err != nil {
				t.Fatal(err)
			}
			if marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin); err != nil || !marker {
				t.Fatal("shadow table hid a committed external change", marker, err)
			}
		})
	}
}

func TestNativePlanHeaderReadsObserveConnectionReplacement(t *testing.T) {
	store, origin := headerReadFixture(t)
	// Reopen with zero connection-local changes before warming classifications.
	store.db.SetMaxIdleConns(0)
	store.db.SetMaxIdleConns(1)
	warmHeaderReads(t, store, origin)
	store.db.SetMaxIdleConns(0)
	other, err := OpenSQLite(store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.db.Exec("UPDATE runs SET record=? WHERE id=?", []byte(`{"native_plan_owner":null}`), origin); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	store.db.SetMaxIdleConns(1)
	if marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin); err != nil || !marker {
		t.Fatal("replacement connection reused another connection's revision", marker, err)
	}
}

func TestNativePlanHeaderReadsKeepOneReadSnapshot(t *testing.T) {
	store, origin := headerReadFixture(t)
	other, err := OpenSQLite(store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var identity any
	if err := conn.Raw(func(driverConn any) error { identity = driverConn; return nil }); err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM runs").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if _, err := other.db.Exec("UPDATE runs SET record=? WHERE id=?", []byte(`{"native_plan_owner":null}`), origin); err != nil {
		t.Fatal(err)
	}
	if marker, err := store.nativePlanFamilyHeadersAt(t.Context(), tx, identity, origin); err != nil || marker {
		t.Fatal("read snapshot changed after an external commit", marker, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin); err != nil || !marker {
		t.Fatal("next read missed the external commit", marker, err)
	}
}

func TestNativePlanHeaderReadsHonorCancellation(t *testing.T) {
	store, origin := headerReadFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.nativePlanFamilyHasMarkers(ctx, origin); !errors.Is(err, context.Canceled) {
		t.Fatal("warm classifications ignored cancellation", err)
	}
}

func TestNativePlanHeaderReadsAllowFamiliesBeyondCache(t *testing.T) {
	store := taskStateStore(t)
	origin := randomID()
	tx, err := store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	record := []byte(`{"padding":"` + strings.Repeat("x", 300) + `"}`)
	for n := 0; n <= maxNativePlanHeaderCacheEntries; n++ {
		if _, err := tx.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", fmt.Sprint(n), "succeeded", record, []byte(`{"version":1}`), "", origin); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	warmHeaderReads(t, store, origin)
	if len(store.nativePlanReads.entries) > maxNativePlanHeaderCacheEntries {
		t.Fatal("header reads retained an unbounded classification cache")
	}
	if _, err := store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", []byte(`{"native_plan":null}`), fmt.Sprint(maxNativePlanHeaderCacheEntries)); err != nil {
		t.Fatal(err)
	}
	if marker, err := store.nativePlanFamilyHasMarkers(t.Context(), origin); err != nil || !marker {
		t.Fatal("cache eviction lost a reserved marker in a large family", marker, err)
	}
}

func TestNativePlanHeaderReadsDoNotCacheBoundVerification(t *testing.T) {
	f := nativeRetentionFixture(t)
	f.store.configureNativePlanVerifier(f.engine)
	var record []byte
	if err := f.store.db.QueryRow("SELECT record FROM runs WHERE id=?", f.root.ID).Scan(&record); err != nil {
		t.Fatal(err)
	}
	// Exercise a family that was large before shrinking back to its genuine
	// bound checkpoint. Header classification alone must never verify a plan.
	large := []byte(`{"native_plan_owner":null,"padding":"` + strings.Repeat("x", 1<<20) + `"}`)
	if _, err := f.store.db.Exec("UPDATE runs SET record=? WHERE id=?", large, f.root.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if marker, err := f.store.nativePlanFamilyHasMarkers(t.Context(), f.root.ID); err != nil || !marker {
			t.Fatal(marker, err)
		}
	}
	if _, err := f.store.db.Exec("UPDATE runs SET record=? WHERE id=?", record, f.root.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err != nil {
			t.Fatal(err)
		}
	}
	before := len(f.engine.calls)
	f.engine.deny = true
	if _, err := f.store.checkpointTaskGroup(t.Context(), f.root.ID); err == nil || len(f.engine.calls) <= before {
		t.Fatal("cached headers hid a new engine verification failure", err, f.engine.calls)
	}
}
