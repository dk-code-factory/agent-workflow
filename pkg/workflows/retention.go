package workflows

import (
	"context"
	"fmt"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
)

// Input history belongs to its originating execution even when a physical
// child is deleted directly. The same predicate also fences each DELETE, so a
// preceding inspection cannot authorize deletion after owner/control changes.
const inputRetentionProtectionQuery = `SELECT 1 FROM runs member JOIN runs origin ON origin.id=member.origin_id
 WHERE member.id=? AND EXISTS(SELECT 1 FROM input_gates g WHERE g.origin_id=origin.id)
 AND (origin.status IN ('running','queued','needs_attention','waiting','interrupted')
 OR (NOT EXISTS(SELECT 1 FROM input_controls c WHERE c.run_id=origin.id AND c.canceled=1)
 AND NOT EXISTS(SELECT 1 FROM cancellations WHERE run_id=origin.id)
 AND (EXISTS(SELECT 1 FROM input_gates g WHERE g.origin_id=origin.id AND g.state IN ('pending','accepted'))
 OR (origin.status='canceled' AND json_extract(CAST(origin.record AS TEXT),'$.failure_class')='canceled'))))`

const retentionDeleteRun = `DELETE FROM runs WHERE id=? AND status NOT IN ('running','queued','needs_attention','waiting','interrupted') AND NOT EXISTS(` + inputRetentionProtectionQuery + `) AND NOT EXISTS(SELECT 1 FROM task_claims WHERE owner_run=runs.id AND state IN ('claimed','unknown'))`

func (s *SQLiteStore) checkInputRetention(ctx context.Context, id string) error {
	var protected bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS("+inputRetentionProtectionQuery+")", id).Scan(&protected); err != nil {
		return err
	}
	if protected {
		return fmt.Errorf("run %s retains recoverable external input; cancel before retention", id)
	}
	return nil
}

// OriginRuns returns the complete reusable closure's records for one owner.
func (s *SQLiteStore) OriginRuns(ctx context.Context, id string) ([]Run, error) {
	if err := s.CheckInvocationCleanup(ctx, id); err != nil {
		return nil, err
	}
	run, snap, err := s.Load(ctx, id)
	if err != nil {
		return nil, err
	}
	origin := nativeString(snap.Metadata, "origin_run_id")
	if origin == "" {
		origin = run.ID
	}
	if origin != id {
		return nil, fmt.Errorf("cleanup originating run %s", origin)
	}
	return s.retentionCandidates(ctx, origin)
}

// RetentionRuns reads terminal family records under an already admitted deletion
// journal. BeginRetention verified the captured native assets before admitting
// that journal; subsequent deletion must not require reopening removed assets.
// This receipt authorizes retirement only and never execution or recovery.
func (s *SQLiteStore) RetentionRuns(ctx context.Context, id string, owner *ownership.Lock) ([]Run, error) {
	if !owner.Holds(s.Dir) {
		return nil, fmt.Errorf("retention requires exclusive workspace ownership")
	}
	plan, err := s.Retention(ctx, id)
	if err != nil {
		return nil, err
	}
	if plan.OriginID != id || plan.Root == "" || (plan.State != "planned" && plan.State != "removing" && plan.State != "database") {
		return nil, fmt.Errorf("origin has no admitted retention journal")
	}
	return s.retentionCandidates(ctx, id)
}

func (s *SQLiteStore) retentionCandidates(ctx context.Context, id string) ([]Run, error) {
	if err := s.CheckInvocationCleanup(ctx, id); err != nil {
		return nil, err
	}
	if err := s.checkInputRetention(ctx, id); err != nil {
		return nil, err
	}
	runs, err := s.listRecords(ctx, "SELECT record,generation,owner FROM runs WHERE origin_id=? OR id=? ORDER BY rowid", id, id)
	if err != nil {
		return nil, err
	}
	out := []Run{}
	for _, candidate := range runs {
		var unresolved int
		if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM task_claims WHERE owner_run=? AND state IN ('claimed','unknown')", candidate.ID).Scan(&unresolved); err != nil {
			return nil, err
		}
		if unresolved > 0 {
			return nil, fmt.Errorf("run %s retains unresolved logical task claims; reconcile before retention", candidate.ID)
		}
		if candidate.Status == RunStatusRunning || candidate.Status == RunStatusQueued || candidate.Status == RunStatusNeedsAttention || candidate.Status == RunStatusWaiting || candidate.Status == RunStatusInterrupted {
			return nil, fmt.Errorf("run %s still requires execution or recovery", candidate.ID)
		}
		out = append(out, candidate)
	}
	return out, nil
}
func (s *SQLiteStore) DeleteOrigin(ctx context.Context, id string) error {
	runs, err := s.OriginRuns(ctx, id)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, run := range runs {
		res, err := tx.ExecContext(ctx, retentionDeleteRun, run.ID, run.ID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return fmt.Errorf("run changed during retention cleanup")
		}
	}
	return tx.Commit()
}
