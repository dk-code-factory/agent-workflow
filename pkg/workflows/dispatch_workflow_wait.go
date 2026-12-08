package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
)

// WaitDispatcherWorkflowStatus observes one original root within the caller's
// existing context. Its scalar wait grants no authority. Every returned result
// comes from a fresh full installed/current/source/family verification.
func (e *Executor) WaitDispatcherWorkflowStatus(ctx context.Context, id, expected string, provenance DispatchProvenance) (*DispatchWorkflowStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store := invocationStore(e.Store)
	if store == nil || provenance.Purpose != "workflow" || provenance.CorrelationKey != "" {
		return nil, fmt.Errorf("enclosing workflow wait requires original binding")
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, fmt.Errorf("workflow wait requires existing caller deadline")
	}
	read := func() (*DispatchWorkflowStatus, error) {
		run, snap, err := e.ReadVerifiedRun(ctx, id)
		if err != nil {
			return nil, err
		}
		projection, err := store.dispatchProjection(ctx, run, snap)
		if err != nil {
			return nil, err
		}
		if run.ID != id || run.OriginID != id || run.NativePlanSHA != expected || snap.NativePlan == nil || snap.NativePlan.SHA256 != expected || projection.Provenance != provenance || snap.RequestID != provenance.AdmissionRequestID() {
			return nil, fmt.Errorf("workflow wait original binding differs")
		}
		var admitted string
		if err = store.db.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", provenance.AdmissionRequestID()).Scan(&admitted); err != nil {
			return nil, err
		}
		if admitted != id {
			return nil, fmt.Errorf("workflow wait original admission differs")
		}

		result := &DispatchWorkflowStatus{Version: 1, Workflow: projection, PlanIdentity: expected, Terminal: dispatchWorkflowTerminal(run.Status), Succeeded: run.Status == RunStatusSucceeded}
		if err = result.Validate(); err != nil {
			return nil, err
		}
		return result, ctx.Err()
	}
	return store.waitDispatcherWorkflowStatus(ctx, id, read)
}

// WaitDispatcherWorkflowRead keeps the complete typed original-root binding at
// entry and at every changed/terminal return. Scalar markers are never results.
func (e *Executor) WaitDispatcherWorkflowRead(ctx context.Context, id string, expected DispatchWorkflowReadExpected) (*DispatchWorkflowStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store := invocationStore(e.Store)
	if store == nil {
		return nil, fmt.Errorf("workflow wait store unavailable")
	}
	if _, ok := ctx.Deadline(); !ok {
		return e.ReadDispatcherWorkflowStatus(ctx, id, expected)
	}
	// Freeze comparison data once for this wait; verifier callbacks cannot
	// change the caller's maps into the next observation's expected authority.
	raw, err := json.Marshal(expected)
	if err != nil {
		return nil, err
	}
	var detached DispatchWorkflowReadExpected
	if err = decodeJSONWithNumbers(raw, &detached); err != nil {
		return nil, err
	}
	expected = detached
	return store.waitDispatcherWorkflowStatus(ctx, id, func() (*DispatchWorkflowStatus, error) { return e.ReadDispatcherWorkflowStatus(ctx, id, expected) })
}

func (store *SQLiteStore) waitDispatcherWorkflowStatus(ctx context.Context, id string, read func() (*DispatchWorkflowStatus, error)) (*DispatchWorkflowStatus, error) {
	// A row may advance between a full read and its exact final SQL fence.
	// Discard every value and perform a new full proof within this SAME caller
	// context. No other error is retryable and no marker is returned as status.
	fresh := func() (*DispatchWorkflowStatus, error) {
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			value, err := read()
			if !errors.Is(err, errHelperObservationAdvanced) {
				return value, err
			}
		}
	}
	// Family advancement during verification invalidates that observation.
	// Database-wide counters only wake the waiter: invocation bookkeeping and
	// other roots must not starve a completed full proof. Keep the BEFORE marker
	// as the baseline so any concurrent write (including a same-length row or
	// admission change) still causes a fresh proof on the next tick. Sampling
	// the later counters would conceal that unverified advancement.
	observe := func() (*DispatchWorkflowStatus, workflowWaitMarker, error) {
		for {
			before, err := store.workflowWaitMarker(ctx, id)
			if err != nil {
				return nil, workflowWaitMarker{}, err
			}
			value, err := fresh()
			if err != nil {
				return nil, workflowWaitMarker{}, err
			}
			after, err := store.workflowWaitMarker(ctx, id)
			if err != nil {
				return nil, workflowWaitMarker{}, err
			}
			if before.family == after.family {
				return value, before, ctx.Err()
			}
		}
	}
	initial, baseline, err := observe()
	if err != nil {
		return nil, err
	}
	if initial.Terminal {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return initial, nil
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			current, err := store.workflowWaitMarker(ctx, id)
			if err != nil {
				return nil, err
			}
			if current != baseline {
				value, verifiedMarker, err := observe()
				if err != nil {
					return nil, err
				}
				if value.Terminal || !reflect.DeepEqual(initial, value) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					return value, nil
				}
				// Checkpoint bookkeeping can advance without changing the complete
				// typed status. Keep waiting inside this caller's original context;
				// neither the marker nor the old proof escapes as a response.
				baseline = verifiedMarker
			}
		}
	}
}

type workflowWaitMarker struct {
	family                    [32]byte
	dataVersion, totalChanges int64
}

func (s *SQLiteStore) workflowWaitMarker(ctx context.Context, id string) (workflowWaitMarker, error) {
	var out workflowWaitMarker
	// Ordinary checkpoint writes always advance updated; include the remaining
	// scalar row fences and lengths too. The bounded family fingerprint remains
	// useful when a pooled SQLite connection is replaced and pragma counters reset.
	rows, err := s.db.QueryContext(ctx, "SELECT id,origin_id,status,generation,owner,updated,length(record),length(snapshot) FROM runs WHERE id=? OR origin_id=? ORDER BY id LIMIT 4097", id, id)
	if err != nil {
		return out, err
	}
	type row struct {
		ID, Origin, Status, Owner, Updated     string
		Generation, RecordBytes, SnapshotBytes int64
	}
	values := []row{}
	root := false
	for rows.Next() {
		var value row
		if err = rows.Scan(&value.ID, &value.Origin, &value.Status, &value.Generation, &value.Owner, &value.Updated, &value.RecordBytes, &value.SnapshotBytes); err != nil {
			break
		}
		if len(values) == 4096 || value.Origin != id {
			err = fmt.Errorf("workflow wait family differs or exceeds bound")
			break
		}
		root = root || value.ID == id
		values = append(values, value)
	}
	if err == nil {
		err = rows.Err()
	}
	closeErr := rows.Close()
	if err != nil {
		return out, err
	}
	if closeErr != nil {
		return out, closeErr
	}
	if !root {
		return out, fmt.Errorf("workflow wait original root missing")
	}
	raw, err := json.Marshal(values)
	if err != nil || len(raw) > 1<<20 {
		return out, fmt.Errorf("workflow wait scalar family exceeds bound")
	}
	out.family = sha256.Sum256(raw)
	if err = s.db.QueryRowContext(ctx, "PRAGMA data_version").Scan(&out.dataVersion); err != nil {
		return out, err
	}
	if err = s.db.QueryRowContext(ctx, "SELECT total_changes()").Scan(&out.totalChanges); err != nil {
		return out, err
	}
	return out, ctx.Err()
}
