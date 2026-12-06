package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type nativeContinuationRow struct {
	Key, Meta string
	Raw       []byte
}
type nativeContinuationFrame map[string][]nativeContinuationRow

// The frame includes SQL indexing/fence columns as well as record bytes. An
// insertion, deletion, alias remap or usage update cannot hide behind an equal
// decoded worker. No cursor or transaction survives a verifier callback.
func readNativeContinuationFrame(ctx context.Context, tx *sql.Tx, root string, selection *nativeContinuationSelection) (nativeContinuationFrame, error) {
	agent, ok := selection.inputs["agent"].(string)
	if !ok || !helperNativeLiteral(agent, 256, false) {
		return nil, fmt.Errorf("native continuation agent differs")
	}
	queries := []struct {
		name, sql string
		args      []any
	}{
		{"attempts", `SELECT a.id,json_array(a.run_id,a.job_id,a.step_id,a.iteration,a.number,a.status),a.record FROM attempts a JOIN runs r ON r.id=a.run_id WHERE r.id=? OR r.origin_id=? ORDER BY a.id`, []any{root, root}},
		{"helper", `SELECT attempt_id,json_array(revision),record FROM action_attempts WHERE attempt_id=?`, []any{selection.helper.AttemptID}},
		{"worker", `SELECT id,json_array(run_id,parent_id,role,status),record FROM workers WHERE id=? AND run_id=?`, []any{agent, root}},
		{"messages", `SELECT id,json_array(worker_id,request_id,sequence,status),record FROM messages WHERE worker_id=? ORDER BY sequence`, []any{agent}},
		{"usage", `SELECT id,json_array(origin_id),record FROM usage_invocations WHERE (origin_id=? AND json_extract(record,'$.worker_id')=?) OR id IN(SELECT id FROM messages WHERE worker_id=?) ORDER BY id`, []any{root, agent, agent}},
		{"observations", `SELECT i.id||char(0)||o.observation_key,json_array(i.id,o.observation_key),o.record FROM usage_invocations i JOIN usage_observations o ON o.invocation_id=i.id WHERE (i.origin_id=? AND json_extract(i.record,'$.worker_id')=?) OR i.id IN(SELECT id FROM messages WHERE worker_id=?) ORDER BY i.id,o.observation_key`, []any{root, agent, agent}},
	}
	out := nativeContinuationFrame{}
	count, size := 0, 0
	for _, query := range queries {
		// Bound SQLite's rowset before the driver copies any payload into Go.
		// This short read transaction already owns a consistent snapshot, so
		// the following SELECT cannot grow after this count/byte preflight.
		var rowsCount, rowsBytes int64
		limitQuery := `WITH bounded(k,m,r) AS (` + query.sql + `) SELECT count(*),coalesce(sum(length(CAST(k AS BLOB))+length(CAST(m AS BLOB))+length(CAST(r AS BLOB))),0) FROM bounded`
		if err := tx.QueryRowContext(ctx, limitQuery, query.args...).Scan(&rowsCount, &rowsBytes); err != nil {
			return nil, err
		}
		if rowsCount < 0 || rowsBytes < 0 || rowsCount > int64(MaxHelperFiles-count) || rowsBytes > int64(maxNativePlanFamilyCheckpointBytes-size) {
			return nil, fmt.Errorf("native continuation journal exceeds bounds")
		}
		rows, err := tx.QueryContext(ctx, query.sql, query.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var row nativeContinuationRow
			if err = rows.Scan(&row.Key, &row.Meta, &row.Raw); err != nil {
				rows.Close()
				return nil, err
			}
			count++
			size += len(row.Key) + len(row.Meta) + len(row.Raw)
			if count > MaxHelperFiles || size > maxNativePlanFamilyCheckpointBytes {
				rows.Close()
				return nil, fmt.Errorf("native continuation journal exceeds bounds")
			}
			out[query.name] = append(out[query.name], row)
			if err = ctx.Err(); err != nil {
				rows.Close()
				return nil, err
			}
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return out, nil
}

func (s *SQLiteStore) nativeContinuationFrame(ctx context.Context, view *helperNativeContinuationView, selection *nativeContinuationSelection) (nativeContinuationFrame, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = view.family.checkRows(ctx, tx); err != nil {
		return nil, err
	}
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	return readNativeContinuationFrame(ctx, tx, view.current.RootRunID, selection)
}

func continuationMeta(values ...any) string { raw, _ := json.Marshal(values); return string(raw) }

func continuationAttempts(frame nativeContinuationFrame) (map[string]*Attempt, error) {
	out := map[string]*Attempt{}
	for _, row := range frame["attempts"] {
		var attempt Attempt
		if decodeJSONWithNumbers(row.Raw, &attempt) != nil || attempt.ID != row.Key || row.Meta != continuationMeta(attempt.RunID, attempt.JobID, attempt.StepID, attempt.Iteration, attempt.Number, attempt.Status) || out[row.Key] != nil {
			return nil, fmt.Errorf("native continuation attempt record differs")
		}
		out[row.Key] = &attempt
	}
	return out, nil
}

func continuationCommitted(view *helperNativeContinuationView, coordinate HelperNativeContinuationCoordinate, attempts map[string]*Attempt) (*Attempt, error) {
	run, _, err := view.checkpoint(coordinate.RunID)
	if err != nil {
		return nil, err
	}
	job, ok := run.Jobs[coordinate.JobID]
	step, exists := job.Steps[coordinate.StepID]
	if !ok || !exists || job.Status != RunStatusSucceeded || job.Error != "" || job.UnsafeFailureClass != "" || job.WorkerUnsafeFailureClass != "" || job.ChildRunID != "" || len(job.Items) != 0 || len(job.Iterations) != 1 || job.Iterations[0].Number != 1 || job.Iterations[0].Status != job.Status || actionHash(job.Iterations[0].Steps) != actionHash(job.Steps) || step.Status != RunStatusSucceeded || step.Error != "" || step.UnsafeFailureClass != "" || step.WorkerUnsafeFailureClass != "" || step.Lifecycle != nil {
		return nil, fmt.Errorf("native continuation occurrence is not committed")
	}
	attempt := attempts[step.AttemptID]
	if attempt == nil || attempt.RunID != run.ID || attempt.JobID != coordinate.JobID || attempt.StepID != coordinate.StepID || attempt.Iteration != coordinate.Iteration || attempt.Status != RunStatusSucceeded || actionHash(attempt.Result) != actionHash(step) || attempt.AgentTask == nil || attempt.RepairCount != 0 || len(attempt.RepairOutputs) != 0 {
		return nil, fmt.Errorf("native continuation committed attempt differs")
	}
	return attempt, nil
}
