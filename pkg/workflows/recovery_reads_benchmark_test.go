package workflows

import (
	"fmt"
	"strings"
	"testing"
)

// Model the fresh helper recovery reads in a growing reusable workflow family.
// Keep checkpoint and family verification in the measurement, including writes
// to an unrelated journal table between reads.
func BenchmarkHelperRecoveryReads(b *testing.B) {
	store, err := OpenSQLite(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { store.Close() })
	origin := randomID()
	record := []byte(`{"version":1,"status":"succeeded","outputs":{"padding":"` + strings.Repeat("x", 32<<10) + `"}}`)
	snapshot := []byte(`{"version":1,"metadata":{"task_group":"fixture"}}`)
	tx, err := store.db.BeginTx(b.Context(), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	for n := range 128 {
		id := fmt.Sprint(n)
		if n == 0 {
			id = origin
		}
		if _, err := tx.ExecContext(b.Context(), "INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", id, "succeeded", record, snapshot, "", origin); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	for range 3 {
		if group, err := store.checkpointTaskGroup(b.Context(), origin); err != nil || group != "fixture" {
			b.Fatal(group, err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := store.db.ExecContext(b.Context(), "INSERT INTO events(run_id,time,type) VALUES(?,?,?)", origin, "", "fixture"); err != nil {
			b.Fatal(err)
		}
		if group, err := store.checkpointTaskGroup(b.Context(), origin); err != nil || group != "fixture" {
			b.Fatal(group, err)
		}
	}
}
