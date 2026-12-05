package main

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type runLogStore interface {
	Events(context.Context, string, int64) ([]workflows.Event, error)
	Load(context.Context, string) (*workflows.Run, workflows.Snapshot, error)
}

func writeRunLogs(ctx context.Context, store runLogStore, id string, after int64, follow bool, out io.Writer) error {
	for {
		terminal := false
		if follow {
			run, _, err := store.Load(ctx, id)
			if err != nil {
				return err
			}
			terminal = run.Status != workflows.RunStatusRunning && run.Status != workflows.RunStatusQueued && run.Status != workflows.RunStatusWaiting && run.Status != workflows.RunStatusInterrupted
		}
		// Read after observing terminal status so the final committed batch is visible.
		events, err := store.Events(ctx, id, after)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err = json.NewEncoder(out).Encode(event); err != nil {
				return err
			}
			after = event.Sequence
		}
		if !follow || terminal && len(events) < 1000 {
			return nil
		}
		if err = pause(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
}
