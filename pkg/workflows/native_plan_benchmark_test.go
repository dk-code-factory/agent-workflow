package workflows

import (
	"fmt"
	"strings"
	"testing"
)

func benchmarkNativePlanHeaderStore(b *testing.B, siblings, padding int) (*SQLiteStore, string, []byte) {
	b.Helper()
	store, err := OpenSQLite(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { store.Close() })
	origin := randomID()
	record := []byte(`{"status":"succeeded","output":"` + strings.Repeat("x", padding) + `"}`)
	snapshot := []byte(`{"version":1,"definitions":"` + strings.Repeat("x", padding) + `"}`)
	tx, err := store.db.BeginTx(b.Context(), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	for n := range siblings {
		if _, err := tx.ExecContext(b.Context(), "INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", fmt.Sprint(n), "succeeded", record, snapshot, "", origin); err != nil {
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
	return store, origin, record
}

// Model a growing ordinary reusable-call family. Header classification must
// remain current after its classifications are warm.
func BenchmarkNativePlanFamilyHeaders(b *testing.B) {
	for _, siblings := range []int{1, 128} {
		b.Run(fmt.Sprintf("siblings=%d", siblings), func(b *testing.B) {
			store, origin, _ := benchmarkNativePlanHeaderStore(b, siblings, 32<<10)
			b.ReportAllocs()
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
			store, origin, record := benchmarkNativePlanHeaderStore(b, 128, 32<<10)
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

func BenchmarkNativePlanFamilyHeadersBeyondCache(b *testing.B) {
	store, origin, _ := benchmarkNativePlanHeaderStore(b, maxNativePlanHeaderCacheEntries+1, 300)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if marker, err := store.nativePlanFamilyHasMarkers(b.Context(), origin); err != nil || marker {
			b.Fatal(marker, err)
		}
	}
}
