package workflows

import (
	"context"
	"database/sql"
	"fmt"
)

type selectedNativeFrame struct {
	rows       nativeContinuationFrame
	selected   *Attempt
	coordinate string
}

type selectedNativeQuery struct {
	name, sql string
	args      []any
}

// No callback, asset read or source restoration occurs with this transaction
// open. SQL indexing columns and raw records are both part of the witness.
func readSelectedNativeFrame(ctx context.Context, tx *sql.Tx, view *helperNativeContinuationView) (*selectedNativeFrame, error) {
	out := &selectedNativeFrame{rows: nativeContinuationFrame{}}
	root := view.current.RootRunID
	query := selectedNativeQuery{"attempts", `SELECT id,json_array(run_id,job_id,step_id,iteration,number,status),record FROM attempts WHERE run_id=? ORDER BY id`, []any{view.current.OriginalAction.RunID}}
	count, size := 0, 0
	if err := readSelectedNativeRows(ctx, tx, out.rows, query, &count, &size); err != nil {
		return nil, err
	}
	attempts, err := continuationAttempts(out.rows)
	if err != nil {
		return nil, err
	}
	out.selected, out.coordinate, err = selectSelectedNativeDependency(view, attempts)
	if err != nil {
		return nil, err
	}
	agent := out.selected.AgentTask.Reference
	if !helperNativeLiteral(agent, 256, false) {
		return nil, fmt.Errorf("selected dependency agent differs")
	}
	queries := []selectedNativeQuery{
		{"helper", `SELECT attempt_id,json_array(revision),record FROM action_attempts WHERE attempt_id=?`, []any{view.current.OriginalAction.AttemptID}},
		{"worker", `SELECT id,json_array(run_id,parent_id,role,status),record FROM workers WHERE id=? AND run_id=?`, []any{agent, root}},
		{"messages", `SELECT id,json_array(worker_id,request_id,sequence,status),record FROM messages WHERE worker_id=? ORDER BY sequence`, []any{agent}},
		{"usage", `SELECT id,json_array(origin_id),record FROM usage_invocations WHERE (origin_id=? AND json_extract(record,'$.worker_id')=?) OR id IN(SELECT id FROM messages WHERE worker_id=?) ORDER BY id`, []any{root, agent, agent}},
		{"observations", `SELECT i.id||char(0)||o.observation_key,json_array(i.id,o.observation_key),o.record FROM usage_invocations i JOIN usage_observations o ON o.invocation_id=i.id WHERE (i.origin_id=? AND json_extract(i.record,'$.worker_id')=?) OR i.id IN(SELECT id FROM messages WHERE worker_id=?) ORDER BY i.id,o.observation_key`, []any{root, agent, agent}},
		{"tools", `SELECT invocation_id||char(0)||call_id,json_array(run_id,generation,invocation_id,call_id,server,tool,fingerprint,status),record FROM tool_calls WHERE invocation_id IN(SELECT id FROM messages WHERE worker_id=?) ORDER BY invocation_id,call_id`, []any{agent}},
	}
	_, snap, err := view.checkpoint(out.selected.RunID)
	if err != nil {
		return nil, err
	}
	key := skillOccurrencePrefix + actionHash([]any{out.selected.JobID, out.selected.StepID, out.selected.Iteration})
	logical := nativeString(snap.Metadata, "iteration_logical_run_id")
	if logical == "" {
		queries = append(queries, selectedNativeQuery{"skill_occurrence", `SELECT CAST(rowid AS TEXT),json_array(run_id,job_id),record FROM iteration_plans WHERE run_id=? AND job_id=? ORDER BY rowid`, []any{out.selected.RunID, key}})
	} else {
		queries = append(queries, selectedNativeQuery{"skill_occurrence", `SELECT CAST(p.rowid AS TEXT),json_array(p.run_id,p.job_id),p.record FROM iteration_plans p JOIN runs r ON r.id=p.run_id WHERE p.job_id=? AND (r.id=? OR r.origin_id=?) AND json_extract(CAST(r.snapshot AS TEXT),'$.metadata.iteration_logical_run_id')=? ORDER BY p.rowid`, []any{key, root, root, logical}})
	}
	for _, query := range queries {
		if err = readSelectedNativeRows(ctx, tx, out.rows, query, &count, &size); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readSelectedNativeRows(ctx context.Context, tx *sql.Tx, out nativeContinuationFrame, q selectedNativeQuery, count, size *int) error {
	var n, b int64
	if err := tx.QueryRowContext(ctx, `WITH bounded(k,m,r) AS (`+q.sql+`) SELECT count(*),coalesce(sum(length(CAST(k AS BLOB))+length(CAST(m AS BLOB))+length(CAST(r AS BLOB))),0) FROM bounded`, q.args...).Scan(&n, &b); err != nil {
		return err
	}
	if n < 0 || b < 0 || n > int64(MaxHelperFiles-*count) || b > int64(maxNativePlanFamilyCheckpointBytes-*size) {
		return fmt.Errorf("selected dependency journal exceeds bounds")
	}
	rows, err := tx.QueryContext(ctx, q.sql, q.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row nativeContinuationRow
		if err = rows.Scan(&row.Key, &row.Meta, &row.Raw); err != nil {
			return err
		}
		*count++
		*size += len(row.Key) + len(row.Meta) + len(row.Raw)
		if *count > MaxHelperFiles || *size > maxNativePlanFamilyCheckpointBytes {
			return fmt.Errorf("selected dependency journal exceeds bounds")
		}
		out[q.name] = append(out[q.name], row)
		if err = ctx.Err(); err != nil {
			return err
		}
	}
	return rows.Err()
}
