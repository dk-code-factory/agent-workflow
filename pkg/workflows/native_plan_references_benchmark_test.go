package workflows

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Reusable children link the same retained bundles. Check the complete fresh
// reference query while varying the number of links to each manifest.
func BenchmarkNativePlanReferences(b *testing.B) {
	for _, siblings := range []int{1, 128, 512} {
		b.Run(fmt.Sprintf("siblings=%d", siblings), func(b *testing.B) {
			store, err := OpenSQLite(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { store.Close() })
			origin := "0"
			tx, err := store.db.BeginTx(b.Context(), nil)
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Rollback()
			for n := range siblings {
				if _, err := tx.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", fmt.Sprint(n), "succeeded", []byte(`{}`), []byte(`{}`), "", origin); err != nil {
					b.Fatal(err)
				}
			}
			for asset := range 4 {
				bundle := AssetBundle{Version: 1, OriginID: origin, ID: fmt.Sprint(asset)}
				for file := range 64 {
					bundle.Entries = append(bundle.Entries, AssetEntry{Path: fmt.Sprintf("helpers/%d-%s.py", file, strings.Repeat("x", 128)), Kind: "file", Mode: 0600, Size: 1024, SHA256: strings.Repeat("a", 64)})
				}
				manifest, err := json.Marshal(bundle)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := tx.Exec("INSERT INTO helper_assets VALUES(?,?,?)", origin, bundle.ID, manifest); err != nil {
					b.Fatal(err)
				}
				for n := range siblings {
					if _, err := tx.Exec("INSERT INTO run_helper_assets VALUES(?,?,?)", fmt.Sprint(n), origin, bundle.ID); err != nil {
						b.Fatal(err)
					}
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if marker, err := store.hasNativePlanReferences(b.Context(), origin); err != nil || marker {
					b.Fatal(marker, err)
				}
			}
		})
	}
}
