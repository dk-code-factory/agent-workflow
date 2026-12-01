package workflows

import (
	"fmt"
	"strings"
	"testing"
)

// Model a growing ordinary reusable-call family. Header classification must
// remain current after its classifications are warm.
func BenchmarkNativePlanFamilyHeaders(b *testing.B) {
	for _, siblings := range []int{1, 128} {
		b.Run(fmt.Sprintf("siblings=%d", siblings), func(b *testing.B) {
			store, err := OpenSQLite(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer store.Close()
			origin := randomID()
			record := []byte(`{"status":"succeeded","output":"` + strings.Repeat("x", 32<<10) + `"}`)
			snapshot := []byte(`{"version":1,"definitions":"` + strings.Repeat("x", 32<<10) + `"}`)
			tx, err := store.db.BeginTx(b.Context(), nil)
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Rollback()
			for n := 0; n < siblings; n++ {
				if _, err := tx.ExecContext(b.Context(), "INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", randomID(), "succeeded", record, snapshot, "", origin); err != nil {
					b.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			if marker, err := store.nativePlanFamilyHasMarkers(b.Context(), origin); err != nil || marker {
				b.Fatal(marker, err)
			}
			b.ReportAllocs()
			b.SetBytes(int64(siblings * (len(record) + len(snapshot))))
			b.ResetTimer()
			for b.Loop() {
				if marker, err := store.nativePlanFamilyHasMarkers(b.Context(), origin); err != nil || marker {
					b.Fatal(marker, err)
				}
			}
		})
	}
}

// Every action writes events and invocation state; one run checkpoint also
// changes while its completed siblings remain immutable.
func BenchmarkNativePlanFamilyHeadersWithWrites(b *testing.B) {
	for _, write := range []string{"unrelated", "checkpoint"} {
		b.Run(write, func(b *testing.B) {
			store, err := OpenSQLite(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer store.Close()
			origin := randomID()
			record := []byte(`{"status":"succeeded","output":"` + strings.Repeat("x", 32<<10) + `"}`)
			snapshot := []byte(`{"version":1,"definitions":"` + strings.Repeat("x", 32<<10) + `"}`)
			tx, err := store.db.BeginTx(b.Context(), nil)
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Rollback()
			for n := range 128 {
				if _, err := tx.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", fmt.Sprint(n), "succeeded", record, snapshot, "", origin); err != nil {
					b.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			for range 3 {
				if marker, err := store.nativePlanFamilyHasMarkers(b.Context(), origin); err != nil || marker {
					b.Fatal(marker, err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				var err error
				if write == "unrelated" {
					_, err = store.db.ExecContext(b.Context(), "INSERT INTO events(run_id,time,type,data) VALUES(?,?,?,?)", "0", "", "fixture", []byte(`{}`))
				} else {
					_, err = store.db.ExecContext(b.Context(), "UPDATE runs SET record=? WHERE id='0'", record)
				}
				if err != nil {
					b.Fatal(err)
				}
				if marker, err := store.nativePlanFamilyHasMarkers(b.Context(), origin); err != nil || marker {
					b.Fatal(marker, err)
				}
			}
		})
	}
}
