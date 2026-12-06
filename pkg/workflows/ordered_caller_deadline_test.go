//go:build linux

package workflows

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestOrderedCallerDeadlineRetainsAllPhysicalChildrenAndRawHooks(t *testing.T) {
	for _, mode := range []string{"completed", "lost-child-terminal", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			e, store, d := containerExecutor(t)
			fixture := &protocolFixture{binding: "ordered-deadline-resource"}
			helper := "on: {workflow_call: {}}\n" + strings.Replace(structuredWorkflow, "protocol: action-v1", "protocol: action-v1\n        caller-deadline: original-context-v1\n        timeout: 1s", 1)
			installProtocolWorkflow(t, e, d, fixture, helper)
			writeWorkflow(t, e.WorkspaceDir, "stage.yml", "on: {workflow_call: {}}\njobs: {helper: {uses: workflows/test.yml}}\n")
			writeWorkflow(t, e.WorkspaceDir, "main.yml", `jobs:
  stages:
    uses: workflows/stage.yml
    for-each:
      items: [{id: first}, {id: second}]
      key: item.id
`)
			tick, err := helperMonotonicNS()
			if err != nil {
				t.Fatal(err)
			}
			originalEnd := tick + int64(30*time.Second)
			budget, err := CaptureCallerDeadline(originalEnd)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel, err := WithOriginalCallerDeadline(t.Context(), budget)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			if mode == "legacy" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				budget = nil
			}
			prepared, err := e.Prepare(ctx, RunRequest{Ref: "workflows/main.yml"})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "lost-child-terminal" {
				_, err = store.db.Exec(`CREATE TRIGGER ordered_deadline_lost_terminal BEFORE UPDATE OF status ON runs WHEN NEW.status='succeeded' AND json_extract(CAST(NEW.record AS TEXT),'$.workflow_ref')='workflows/stage.yml' BEGIN SELECT RAISE(ABORT,'fixture lost child terminal write'); END`)
				if err != nil {
					t.Fatal(err)
				}
			}
			run, err := e.Resume(ctx, prepared.ID, nil, false)
			if mode == "lost-child-terminal" {
				if err == nil || run == nil {
					t.Fatal("lost terminal fault not reached", run, err)
				}
				if _, err = store.db.Exec("DROP TRIGGER ordered_deadline_lost_terminal"); err != nil {
					t.Fatal(err)
				}
				if err = store.Recover(t.Context()); err != nil {
					t.Fatal(err)
				}
				// A later caller context does not replace the admitted thirty-second end.
				later, stop := context.WithTimeout(t.Context(), time.Minute)
				run, err = e.Resume(later, prepared.ID, nil, false)
				stop()
			}
			if err != nil || run == nil || run.Status != RunStatusSucceeded {
				t.Fatal(run, err)
			}
			fixture.mu.Lock()
			requests := append([]map[string]any(nil), fixture.requests...)
			executions := fixture.execute
			fixture.mu.Unlock()
			if executions != 2 || len(requests) < 6 {
				t.Fatal("physical helper evidence incomplete", executions, len(requests))
			}
			helperIDs := map[string]bool{}
			for _, request := range requests {
				raw := request["caller_deadline"].(map[string]any)
				end, err := raw["end_ns"].(json.Number).Int64()
				if err != nil || end <= 0 || mode != "legacy" && end > originalEnd {
					t.Fatal("raw hook renewed original end", raw, err)
				}
				scope := raw["scope"].(map[string]any)
				if scope["phase"] != request["phase"] || !JSONValuesEqual(scope["runtime_owner"], request["runtime_owner"]) {
					t.Fatal("raw deadline scope differs", request)
				}
				helperIDs[request["context"].(map[string]any)["run_id"].(string)] = true
			}
			if len(helperIDs) != 2 {
				t.Fatal("original physical helper handles missing", helperIDs)
			}
			t.Logf("observed %d raw helper hooks, two executions, original end %d", len(requests), originalEnd)
			checkFamily := func(s *SQLiteStore, expected int) {
				t.Helper()
				rows, err := s.db.Query("SELECT id,record,snapshot,generation,owner FROM runs WHERE id=? OR origin_id=?", run.ID, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				count := 0
				for rows.Next() {
					var id, owner string
					var record, snapshot []byte
					var generation int64
					if err = rows.Scan(&id, &record, &snapshot, &generation, &owner); err != nil {
						t.Fatal(err)
					}
					_, snap, err := decodeNativePlanCheckpoint(record, snapshot, generation, owner, true)
					if err != nil || !reflect.DeepEqual(snap.CallerDeadline, budget) {
						t.Fatalf("physical child %s lost original caller budget: got=%+v want=%+v err=%v", id, snap.CallerDeadline, budget, err)
					}
					count++
				}
				if err = rows.Err(); err != nil || count != expected {
					t.Fatal("physical family incomplete", count, err)
				}
			}
			checkFamily(store, 5)
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenSQLite(store.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			e.Store = reopened
			later, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			if _, err = e.Resume(later, run.ID, nil, false); err != nil {
				t.Fatal("cold retained result", err)
			}
			// Completed structured helpers add one read-only validation run. Its
			// copied snapshot must retain the original budget too.
			checkFamily(reopened, 6)
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			for _, request := range fixture.requests {
				raw := request["caller_deadline"].(map[string]any)
				end, err := raw["end_ns"].(json.Number).Int64()
				if err != nil || mode != "legacy" && end > originalEnd {
					t.Fatal("cold validation renewed caller end", raw, err)
				}
			}
			if fixture.execute != 2 {
				t.Fatal("cold result replayed helpers", fixture.execute)
			}
		})
	}
}
