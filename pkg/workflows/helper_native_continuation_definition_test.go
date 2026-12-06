package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestHelperNativeContinuationCapturedCatalogDefinition(t *testing.T) {
	child := strings.Replace(nativeContinuationChild, "    inputs:\n", "    inputs:\n      definition: {type: string, default: review}\n", 1)
	child = strings.Replace(child, "agent: reviewer.yaml", "agent: {select: '${{ inputs.definition }}', definitions: {review: reviewer.yaml}}", 1)
	reads := 0
	e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		out, err := continuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		if out.Delivery.Model != "fixture-model" || out.DefinitionIdentity == "" {
			return fmt.Errorf("captured catalog definition missing")
		}
		reads++
		return nil
	}, child)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || reads != 3 {
		t.Fatal("actual captured catalog repeat", err, reads)
	}
}

func TestHelperNativeContinuationDefinitionCannotComeFromPairedJournal(t *testing.T) {
	checked := false
	e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		original, err := continuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		var workerBytes, attemptBytes []byte
		if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=?", original.Agent).Scan(&workerBytes); err != nil {
			return err
		}
		if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM attempts WHERE id=?", original.Original.SelectedAttemptID).Scan(&attemptBytes); err != nil {
			return err
		}
		var worker Worker
		var attempt Attempt
		if decodeJSONWithNumbers(workerBytes, &worker) != nil || decodeJSONWithNumbers(attemptBytes, &attempt) != nil {
			return fmt.Errorf("fixture original records unavailable")
		}
		worker.Definition.Bytes = "changed paired journal definition"
		attempt.AgentTask.Input.Definition.Bytes = worker.Definition.Bytes
		changedWorker, _ := json.Marshal(worker)
		changedAttempt, _ := json.Marshal(attempt)
		tx, err := s.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE workers SET record=? WHERE id=?", changedWorker, worker.ID); err != nil {
			tx.Rollback()
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE attempts SET record=? WHERE id=?", changedAttempt, attempt.ID); err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		_, readErr := continuationRPC(ctx, s, ac)
		if _, err = s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE workers SET record=? WHERE id=?", workerBytes, worker.ID); err != nil {
			return err
		}
		if _, err = s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE attempts SET record=? WHERE id=?", attemptBytes, attempt.ID); err != nil {
			return err
		}
		if readErr == nil {
			return fmt.Errorf("paired worker/dispatch journal invented captured definition")
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal("paired source injury", err, checked)
	}
}
