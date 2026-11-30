package workflows

import (
	"fmt"
	"strings"
	"testing"
)

// Model a growing ordinary reusable-call family. Header classification must
// still inspect current sibling bytes even after its classifications are warm.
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
