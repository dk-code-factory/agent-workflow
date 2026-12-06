package workflows

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Private to one full family observation. Original parent checkpoints and
// independent admission links require physical children; source declarations
// alone never imply that a child or recovery-validation run was admitted.
type nativePlanRequiredFamily struct {
	origin, source, record string
	children               map[string]nativePlanRequiredChild
	ordered                map[string]map[string]bool
	journals               map[string][32]byte
	bytes                  int
}
type nativePlanRequiredChild struct {
	parent, job string
	iteration   int
	ordered     bool
}

func newNativePlanRequiredFamily(origin string, binding *NativePlanBinding) *nativePlanRequiredFamily {
	if binding == nil || binding.Source == nil || binding.Record == nil {
		return nil
	}
	return &nativePlanRequiredFamily{origin: origin, source: binding.Source.ID, record: binding.Record.ID, children: map[string]nativePlanRequiredChild{}, ordered: map[string]map[string]bool{}, journals: map[string][32]byte{}}
}

const nativePlanLinkedFamilyRows = `SELECT r.id,r.record,r.snapshot,r.generation,r.owner,r.origin_id FROM runs r WHERE r.id IN (SELECT id FROM runs WHERE id=? OR origin_id=? UNION SELECT a.run_id FROM run_helper_assets a WHERE a.asset_origin=? AND a.asset_id=? AND EXISTS(SELECT 1 FROM run_helper_assets b WHERE b.run_id=a.run_id AND b.asset_origin=? AND b.asset_id=?)) ORDER BY r.rowid`

func (v *nativePlanRequiredFamily) rowQuery() (string, []any) {
	return nativePlanLinkedFamilyRows, []any{v.origin, v.origin, v.origin, v.source, v.origin, v.record}
}

func (v *nativePlanRequiredFamily) add(child string, required nativePlanRequiredChild) error {
	if child == "" || len(child) != 32 || !hexID(child) || required.parent == "" || required.job == "" {
		return nativePlanInvalid()
	}
	if old, ok := v.children[child]; ok {
		if old != required {
			return nativePlanInvalid()
		}
		return nil
	}
	if len(v.children) >= MaxHelperFiles {
		return nativePlanInvalid()
	}
	v.children[child] = required
	return nil
}

func (v *nativePlanRequiredFamily) observe(run *Run, snap Snapshot) error {
	if v == nil {
		return nil
	}
	definition := snap.Definitions[run.WorkflowRef]
	if definition == nil {
		return nativePlanInvalid()
	}
	for jobID, job := range definition.Jobs {
		result := run.Jobs[jobID]
		if job.ForEach != nil {
			if v.ordered[run.ID] == nil {
				v.ordered[run.ID] = map[string]bool{}
			}
			v.ordered[run.ID][jobID] = true
			for _, item := range result.Items {
				if nativePlanOrderedChildNotAdmitted(item) {
					continue
				}
				if item.Attempt <= 0 || item.Number <= 0 || item.ChildID != iterationChildID(run.ID, jobID, item.Key, item.Attempt) {
					return nativePlanInvalid()
				}
				if err := v.add(item.ChildID, nativePlanRequiredChild{parent: run.ID, job: jobID, ordered: true}); err != nil {
					return err
				}
			}
			continue
		}
		if job.Uses == "" {
			continue
		}
		require := func(number int, child string) error {
			if number <= 0 || child != reusableChildID(run.ID, jobID, number) {
				return nativePlanInvalid()
			}
			return v.add(child, nativePlanRequiredChild{parent: run.ID, job: jobID, iteration: number})
		}
		if result.ChildRunID != "" {
			number := initialJobIteration
			if len(result.Iterations) > 0 {
				number = result.Iterations[len(result.Iterations)-1].Number
			}
			if err := require(number, result.ChildRunID); err != nil {
				return err
			}
		}
		for index, iteration := range result.Iterations {
			// These are exactly the existing recovery distinction: a skipped or
			// terminal-before-admission final call has no obligatory physical child.
			failedBeforeAdmission := iteration.Status == RunStatusFailed && result.Status == RunStatusFailed && len(result.ChildJobs) == 0 && len(result.Outputs) == 0 && len(result.Steps) == 0 && len(iteration.Outputs) == 0
			notAdmitted := (iteration.Status == RunStatusCanceled || iteration.Status == RunStatusInterrupted || failedBeforeAdmission) && index == len(result.Iterations)-1 && result.ChildRunID == "" && len(iteration.Steps) == 0
			if iteration.Status == RunStatusSkipped || notAdmitted {
				continue
			}
			if err := require(iteration.Number, reusableChildID(run.ID, jobID, iteration.Number)); err != nil {
				return err
			}
		}
	}
	return nil
}

func nativePlanOrderedChildNotAdmitted(item IterationItemResult) bool {
	return item.Status == "pending" || item.Status == "interrupted" && len(item.Jobs) == 0 && len(item.Outputs) == 0 && (item.FailureClass == "canceled" && item.Error == context.Canceled.Error() || item.FailureClass == "timeout" && item.Error == context.DeadlineExceeded.Error() || item.FailureClass == "owner_loss" && item.Error == "child completion was not committed")
}

func (v *nativePlanRequiredFamily) readOrdered(ctx context.Context, query nativePlanOrderedQuery) error {
	for parent, jobs := range v.ordered {
		for job := range jobs {
			var raw []byte
			var plan IterationPlan
			planErr := query.QueryRowContext(ctx, "SELECT record FROM iteration_plans WHERE run_id=? AND job_id=?", parent, job).Scan(&raw)
			if planErr != nil && !errors.Is(planErr, sql.ErrNoRows) {
				return planErr
			}
			if planErr == nil && (len(raw) > maxNativePlanFamilyCheckpointBytes || decodeJSONWithNumbers(raw, &plan) != nil || plan.RunID != parent || plan.JobID != job) {
				return nativePlanInvalid()
			}
			rows, err := query.QueryContext(ctx, "SELECT item_key,number,phase,record FROM iteration_attempts WHERE run_id=? AND job_id=? ORDER BY rowid", parent, job)
			if err != nil {
				return err
			}
			for rows.Next() {
				var key, phase string
				var attempt int
				var record []byte
				if err = rows.Scan(&key, &attempt, &phase, &record); err != nil {
					break
				}
				var item IterationItemResult
				if planErr != nil || len(record) > maxNativePlanFamilyCheckpointBytes || decodeJSONWithNumbers(record, &item) != nil || item.Fingerprint != iterationResultHash(item) || item.PlanFingerprint != plan.Fingerprint || item.Number < 1 || item.Number > len(plan.Items) || item.Key != key || item.Attempt != attempt || attempt < 1 || item.ChildID != iterationChildID(parent, job, key, attempt) || plan.Items[item.Number-1].Key != key {
					err = nativePlanInvalid()
					break
				}
				identity, _ := json.Marshal([]any{parent, job, key, attempt, phase})
				entry := string(identity)
				if _, duplicate := v.journals[entry]; duplicate || len(entry)+32 > maxNativePlanFamilyCheckpointBytes-v.bytes {
					err = nativePlanInvalid()
					break
				}
				v.journals[entry] = sha256.Sum256(record)
				v.bytes += len(entry) + 32
				if !nativePlanOrderedChildNotAdmitted(item) {
					err = v.add(item.ChildID, nativePlanRequiredChild{parent: parent, job: job, ordered: true})
					if err != nil {
						break
					}
				}
				if err = ctx.Err(); err != nil {
					break
				}
			}
			err = errors.Join(err, rows.Err(), rows.Close())
			if err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// Native associations are committed atomically with Admit. Both exact root
// source and record links are required; arbitrary helper assets cannot create
// family membership. Missing/foreign rows refuse rather than joining a family.
func (v *nativePlanRequiredFamily) checkLinks(ctx context.Context, query nativePlanOrderedQuery, members map[string]bool) error {
	if v == nil {
		return nil
	}
	rows, err := query.QueryContext(ctx, `SELECT a.run_id,r.origin_id FROM run_helper_assets a LEFT JOIN runs r ON r.id=a.run_id WHERE a.asset_origin=? AND a.asset_id=? AND EXISTS(SELECT 1 FROM run_helper_assets b WHERE b.run_id=a.run_id AND b.asset_origin=? AND b.asset_id=?) LIMIT 4097`, v.origin, v.source, v.origin, v.record)
	if err != nil {
		return err
	}
	linked := map[string]bool{}
	for rows.Next() {
		var id string
		var origin sql.NullString
		if err = rows.Scan(&id, &origin); err != nil {
			break
		}
		if len(linked) >= MaxHelperFiles || !origin.Valid || origin.String != v.origin || !members[id] || linked[id] {
			err = nativePlanInvalid()
			break
		}
		linked[id] = true
		if err = ctx.Err(); err != nil {
			break
		}
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	if len(linked) != len(members) {
		return nativePlanInvalid()
	}
	return nil
}

func (v *nativePlanRequiredFamily) checkRequired(members map[string]bool) error {
	if v == nil {
		return nil
	}
	for id := range v.children {
		if !members[id] {
			return nativePlanInvalid()
		}
	}
	return nil
}

func (v *nativePlanRequiredFamily) checkFinal(ctx context.Context, tx *sql.Tx, members map[string]bool) error {
	if v == nil {
		return nil
	}
	if err := v.checkLinks(ctx, tx, members); err != nil {
		return err
	}
	after := newNativePlanRequiredFamily(v.origin, &NativePlanBinding{Source: &AssetBundle{ID: v.source}, Record: &AssetBundle{ID: v.record}})
	after.ordered = v.ordered
	if err := after.readOrdered(ctx, tx); err != nil {
		return err
	}
	for key, hash := range v.journals {
		if after.journals[key] != hash {
			return fmt.Errorf("original ordered child journal changed during family observation")
		}
	}
	if err := v.checkRequired(members); err != nil {
		return err
	}
	return after.checkRequired(members)
}
