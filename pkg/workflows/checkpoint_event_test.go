package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckpointEventVersionFraming(t *testing.T) {
	// The writer's marker must precede all other fields in the retained bytes.
	encoded, err := json.Marshal(runCheckpointEvent{EventVersion: 2, ID: "fixture", Status: RunStatusRunning})
	if err != nil || !bytes.HasPrefix(encoded, []byte(runCheckpointEventPrefix)) {
		t.Fatalf("checkpoint framing changed: %s %v", encoded, err)
	}
	for _, tc := range []struct {
		name, kind, payload string
		version             int
	}{
		{"new checkpoint", "run.running", string(encoded), 2},
		{"legacy run", "run.running", `{"version":1,"jobs":{"first":{"outputs":{"event_version":2}}}}`, 1},
		{"specialized run event", "run.resume_admitted", `{"execution_generation":2}`, 1},
		{"other event kind", "attempt.succeeded", string(encoded), 1},
		{"unsupported marker", "run.running", `{"event_version":3,"id":"fixture"}`, 1},
		// A deliberately invalid tail distinguishes framing from a full JSON
		// scan. Inspection has never promised to validate raw event payloads.
		{"new marker without payload validation", "run.running", runCheckpointEventPrefix + `"id":`, 2},
		{"legacy without payload validation", "run.running", `{"version":1,"jobs":`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkpointEventVersion(tc.kind, json.RawMessage(tc.payload)); got != tc.version {
				t.Fatalf("version=%d want=%d", got, tc.version)
			}
		})
	}
}

func TestCheckpointEventGrowth(t *testing.T) {
	ctx := context.Background()
	var previousEvents, previousCheckpoints int64
	for _, jobs := range []int{100, 200, 400} {
		t.Run(fmt.Sprint(jobs), func(t *testing.T) {
			dir := t.TempDir()
			store, err := OpenSQLite(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			run := &Run{Version: 1, ID: "growth-fixture", Generation: 1, Status: RunStatusRunning,
				StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Jobs: map[string]JobExecution{}}
			if err = store.Admit(ctx, run, Snapshot{Version: 1}); err != nil {
				t.Fatal(err)
			}
			output := strings.Repeat("x", 1024)
			var checkpointBytes, legacyEventBytes int64
			for i := 0; i < jobs; i++ {
				id := fmt.Sprintf("job-%04d", i)
				run.Jobs[id] = JobExecution{ID: id, Status: RunStatusSucceeded, Complete: true, Outputs: map[string]any{"text": output}}
				checkpoint, encodeErr := marshalRunRecord(run)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				checkpointBytes += int64(len(checkpoint))
				legacy, encodeErr := json.Marshal(run)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				legacyEventBytes += int64(len(legacy))
				if err = store.Save(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			events, err := store.Events(ctx, run.ID, 0)
			if err != nil || len(events) != jobs+1 {
				t.Fatalf("events=%d err=%v", len(events), err)
			}
			var eventBytes int64
			for _, event := range events[1:] {
				if event.Version != 2 || event.Type != "run.running" || strings.Contains(string(event.Data), output) || strings.Contains(string(event.Data), "\"jobs\"") {
					t.Fatalf("unexpected checkpoint event: %+v", event)
				}
				eventBytes += int64(len(event.Data))
			}
			if previousEvents != 0 && eventBytes != 2*previousEvents {
				t.Fatalf("progress event bytes are not linear: previous=%d current=%d", previousEvents, eventBytes)
			}
			if previousCheckpoints != 0 && checkpointBytes < 3*previousCheckpoints {
				t.Fatalf("fixture no longer distinguishes aggregate checkpoint growth: previous=%d current=%d", previousCheckpoints, checkpointBytes)
			}
			previousEvents, previousCheckpoints = eventBytes, checkpointBytes
			loaded, _, err := store.Load(ctx, run.ID)
			if err != nil || len(loaded.Jobs) != jobs || loaded.Jobs["job-0000"].Outputs["text"] != output {
				t.Fatalf("durable aggregate changed: jobs=%d err=%v", len(run.Jobs), err)
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			stat, err := os.Stat(filepath.Join(dir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("jobs=%d progress_event_bytes=%d legacy_event_bytes=%d aggregate_serialization_bytes=%d aggregate_record_write_bytes=%d closed_db_bytes=%d", jobs, eventBytes, legacyEventBytes, checkpointBytes, 2*checkpointBytes, stat.Size())
		})
	}
}

func TestCheckpointEventVersionsAndGenerations(t *testing.T) {
	ctx := context.Background()
	store, run := executionStore(t)
	// A retained full-run event remains byte-for-byte readable as version 1.
	legacy, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = addEvent(ctx, tx, run.ID, "run.failed", run); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(ctx, run.ID, "resume-event-fixture", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = RunStatusRunning
	if err = store.Claim(ctx, resumed, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	if err = store.Save(ctx, resumed); err != nil {
		t.Fatal(err)
	}
	child := &Run{Version: 1, ID: randomID(), OriginID: run.ID, Generation: 3, Status: RunStatusSucceeded}
	if err = store.Admit(ctx, child, Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": run.ID}}); err != nil {
		t.Fatal(err)
	}
	if err = store.Save(ctx, child); err != nil {
		t.Fatal(err)
	}
	// Reopen to prove version selection comes from retained payloads, not memory.
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenSQLite(store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	events, err := store.Events(ctx, run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var previous int64
	var generations []int64
	for i, event := range events {
		if event.Sequence <= previous {
			t.Fatal("event ordering changed")
		}
		previous = event.Sequence
		if i == 1 && (event.Version != 1 || string(event.Data) != string(legacy)) {
			t.Fatalf("legacy payload changed: %+v", event)
		}
		if event.Version == 2 {
			var transition runCheckpointEvent
			if err = json.Unmarshal(event.Data, &transition); err != nil {
				t.Fatal(err)
			}
			if transition.ID != event.RunID || event.Type != "run."+transition.Status {
				t.Fatalf("identity/status mismatch: %+v %+v", event, transition)
			}
			generations = append(generations, transition.Generation)
			if transition.ID == child.ID && transition.OriginID != run.ID {
				t.Fatal("child origin missing")
			}
		}
	}
	if fmt.Sprint(generations) != "[1 2 3]" {
		t.Fatalf("generation correlation changed: %v", generations)
	}
	tail, err := store.Events(ctx, run.ID, events[len(events)-2].Sequence)
	if err != nil || len(tail) != 1 || tail[0].Sequence != previous || tail[0].RunID != child.ID {
		t.Fatalf("cursor or child inspection changed: %+v %v", tail, err)
	}
}

func TestCheckpointEventRedaction(t *testing.T) {
	store, run := executionStore(t)
	run.Error = "failed with secret-value"
	run.FailureClass = "execution"
	run.Outputs = map[string]any{"secret": "secret-value"}
	redacted := redactedStore{Journal: store, secrets: map[string]string{"token": "secret-value"}}
	if err := redacted.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	events, err := store.Events(t.Context(), run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.Version != 2 || strings.Contains(string(last.Data), "secret-value") || !strings.Contains(string(last.Data), "[REDACTED]") {
		t.Fatalf("unsafe or missing diagnostic: %+v", last)
	}
}

func TestCheckpointEventPendingInputResume(t *testing.T) {
	e, store := durableExecutor(t, `jobs: {ask: {steps: [{uses: input/wait, with: {prompt: q, evidence-id: e}}]}}`, nil)
	run, err := e.Run(t.Context(), RunRequest{Ref: "workflows/main.yml"})
	if err != nil || run.Status != RunStatusWaiting {
		t.Fatalf("input wait: %+v %v", run, err)
	}
	before, err := store.Events(t.Context(), run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(t.Context(), run.ID, "still-waiting", false, 10)
	if err != nil || resumed.Status != RunStatusWaiting || resumed.Generation != run.Generation {
		t.Fatalf("pending resume changed admission: %+v %v", resumed, err)
	}
	after, err := store.Events(t.Context(), run.ID, before[len(before)-1].Sequence)
	if err != nil || len(after) != 1 || after[0].Type != "run.waiting" || after[0].Version != 2 {
		t.Fatalf("pending wait publication: %+v %v", after, err)
	}
	var transition runCheckpointEvent
	if err = json.Unmarshal(after[0].Data, &transition); err != nil || transition.Generation != run.Generation || !transition.FinishedAt.IsZero() {
		t.Fatalf("pending wait metadata: %+v %v", transition, err)
	}
}
