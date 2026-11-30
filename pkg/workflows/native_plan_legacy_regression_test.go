package workflows

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
)

func TestNativePlanLegacyFamiliesKeepHistoricalReadAndExportBehavior(t *testing.T) {
	for _, variant := range []string{"deleted-root", "over-source-count"} {
		t.Run(variant, func(t *testing.T) {
			store := retainedAssetStore(t)
			root := &Run{ID: randomID(), Version: 1, WorkflowRef: "workflows/main.yml", Status: RunStatusSucceeded}
			snapshot := Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": root.ID}}
			if err := store.Admit(t.Context(), root, snapshot); err != nil {
				t.Fatal(err)
			}
			// Small checkpoint rows exercise historical family enumeration; no
			// workflow/worker fanout or provider processes are executed.
			children := 1
			if variant == "over-source-count" {
				children = MaxHelperFiles
			}
			snap, err := json.Marshal(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := store.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			insert, err := tx.Prepare("INSERT INTO runs(id,status,record,snapshot,updated,origin_id,generation,owner,admitted) VALUES(?,?,?,?,?,?,1,'',0)")
			if err != nil {
				t.Fatal(err)
			}
			defer insert.Close()
			child := ""
			for n := 0; n < children; n++ {
				child = reusableChildID(root.ID, fmt.Sprint(n), 1)
				run := &Run{ID: child, Version: 1, Generation: 1, WorkflowRef: "workflows/child.yml", Status: RunStatusSucceeded}
				raw, err := json.Marshal(run)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := insert.Exec(child, run.Status, raw, snap, "", root.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := insert.Close(); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if variant == "deleted-root" {
				if err := store.Delete(t.Context(), root.ID); err != nil {
					t.Fatal("supported ordinary root deletion failed", err)
				}
			}
			if _, _, err := store.Load(t.Context(), child); err != nil {
				t.Fatal("ordinary family acquired a native capture prerequisite", err)
			}
			if err := store.Recover(t.Context()); err != nil {
				t.Fatal("ordinary retained family blocked global recovery", err)
			}
			owner, err := ownership.Own(store.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			if err := store.Backup(t.Context(), filepath.Join(t.TempDir(), "legacy.db"), owner); err != nil {
				t.Fatal("ordinary retained family blocked backup", err)
			}
			if err := store.RecoveryBundle(t.Context(), filepath.Join(t.TempDir(), "legacy.tar.gz"), owner); err != nil {
				t.Fatal("ordinary retained family blocked recovery export", err)
			}
		})
	}
}
