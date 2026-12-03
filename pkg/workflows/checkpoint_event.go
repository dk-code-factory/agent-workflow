package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

const runCheckpointEventPrefix = `{"event_version":2,`

// runCheckpointEvent is inspection metadata, never a recovery checkpoint.
// The explicit marker distinguishes new payloads from retained version-1 Run
// payloads without rewriting event history or changing the state schema.
type runCheckpointEvent struct {
	// Keep this marker first: the retained encoding has a fixed prefix so Events
	// can identify it without parsing legacy aggregates on its SQL connection.
	EventVersion int       `json:"event_version"`
	ID           string    `json:"id"`
	OriginID     string    `json:"origin_run_id,omitempty"`
	Generation   int64     `json:"execution_generation"`
	WorkflowRef  string    `json:"workflow_ref"`
	Status       string    `json:"status"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at"`
	FailureClass string    `json:"failure_class,omitempty"`
	Error        string    `json:"error,omitempty"`
}

func addRunCheckpointEvent(ctx context.Context, tx *sql.Tx, r *Run) error {
	return addEvent(ctx, tx, r.ID, "run."+r.Status, runCheckpointEvent{
		EventVersion: 2, ID: r.ID, OriginID: r.OriginID,
		Generation: r.Generation, WorkflowRef: r.WorkflowRef, Status: r.Status,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
		FailureClass: r.FailureClass, Error: r.Error,
	})
}

func checkpointEventVersion(kind string, data json.RawMessage) int {
	// addEvent persists the writer's exact JSON bytes. This is framing detection,
	// not payload validation; inspection continues to return retained data as-is.
	if strings.HasPrefix(kind, "run.") && bytes.HasPrefix(data, []byte(runCheckpointEventPrefix)) {
		return 2
	}
	return 1
}
