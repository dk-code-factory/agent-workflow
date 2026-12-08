package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestSelectedNativeContinuationFinalFence(t *testing.T) {
	for _, injury := range []string{"worker", "message", "attempt", "helper", "new-message", "usage-added", "owner-generation", "admission", "finalizing", "family-source", "occurrence", "current-policy", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			var engine *selectedDependencyEngine
			checked := false
			e, _, current, req := selectedContinuationFixture(t, "codex-app-server@0.173.0/local-skill-no-delegation-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				if checked {
					return nil
				}
				checked = true
				got, err := selectedContinuationRPC(ctx, s, ac)
				if err != nil {
					return err
				}
				before := engine.proofs.Load()
				calls := 0
				changed := false
				var restore func() error
				engine.after = func() error {
					calls++
					if calls != 2 {
						return nil
					}
					changed = true
					switch injury {
					case "current-policy":
						return fmt.Errorf("fixture current verification policy revoked")
					case "family-source":
						var raw []byte
						if err := s.store.db.QueryRowContext(ctx, "SELECT snapshot FROM runs WHERE id=?", ac.RunID).Scan(&raw); err != nil {
							return err
						}
						if _, err := s.store.db.ExecContext(ctx, "UPDATE runs SET snapshot=? WHERE id=?", append([]byte(" "), raw...), ac.RunID); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE runs SET snapshot=? WHERE id=?", raw, ac.RunID)
							return err
						}
					case "occurrence":
						p := got.Continuation.Producer
						key := skillOccurrencePrefix + actionHash([]any{p.JobID, p.StepID, p.Iteration})
						var row int64
						var raw []byte
						if err := s.store.db.QueryRowContext(ctx, "SELECT rowid,record FROM iteration_plans WHERE run_id=? AND job_id=?", p.RunID, key).Scan(&row, &raw); err != nil {
							return err
						}
						if _, err := s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET record=? WHERE rowid=?", append([]byte(" "), raw...), row); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE iteration_plans SET record=? WHERE rowid=?", raw, row)
							return err
						}

					case "worker", "message", "attempt", "helper":
						table, key, id := "workers", "id", got.Continuation.Agent
						if injury == "message" {
							table, id = "messages", got.Continuation.Original.InvocationID
						}
						if injury == "attempt" {
							table, id = "attempts", got.Continuation.Original.SelectedAttemptID
						}
						if injury == "helper" {
							table, key, id = "action_attempts", "attempt_id", ac.AttemptID
						}
						var raw []byte
						if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM "+table+" WHERE "+key+"=?", id).Scan(&raw); err != nil {
							return err
						}
						// Valid JSON with unchanged decoded fields is still a raw-row injury.
						changedRaw := append([]byte(" \n"), raw...)
						if _, err := s.store.db.ExecContext(ctx, "UPDATE "+table+" SET record=? WHERE "+key+"=?", changedRaw, id); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE "+table+" SET record=? WHERE "+key+"=?", raw, id)
							return err
						}
					case "new-message":
						var raw []byte
						if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM messages WHERE id=?", got.Continuation.Original.InvocationID).Scan(&raw); err != nil {
							return err
						}
						var m WorkerMessage
						if err := decodeJSONWithNumbers(raw, &m); err != nil {
							return err
						}
						m.ID = "concurrent-added-message"
						m.RequestID = "concurrent-added-request"
						m.Sequence = 2
						raw, _ = json.Marshal(m)
						if _, err := s.store.db.ExecContext(ctx, "INSERT INTO messages(id,worker_id,request_id,sequence,status,record) VALUES(?,?,?,?,?,?)", m.ID, m.WorkerID, m.RequestID, m.Sequence, m.Status, raw); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM messages WHERE id=?", m.ID)
							return err
						}
					case "usage-added":
						raw, _ := json.Marshal(UsageObservation{Scope: "worker", Complete: false})
						if _, err := s.store.db.ExecContext(ctx, "INSERT INTO usage_observations(invocation_id,observation_key,record) VALUES(?,?,?)", got.Continuation.Original.InvocationID, "concurrent-added", raw); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM usage_observations WHERE invocation_id=? AND observation_key='concurrent-added'", got.Continuation.Original.InvocationID)
							return err
						}
					case "owner-generation":
						if _, err := s.store.db.ExecContext(ctx, "UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE runs SET generation=generation-1 WHERE id=?", ac.RunID)
							return err
						}
					case "admission":
						request := got.Continuation.CurrentRun.Provenance.AdmissionRequestID()
						if _, err := s.store.db.ExecContext(ctx, "UPDATE admission_requests SET run_id='foreign' WHERE request_id=?", request); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE admission_requests SET run_id=? WHERE request_id=?", got.Continuation.CurrentRun.RootRunID, request)
							return err
						}
					case "finalizing":
						if _, err := s.store.db.ExecContext(ctx, "UPDATE executions SET finalizing=1 WHERE run_id=? AND generation=?", got.Continuation.CurrentRun.RuntimeOwner.RunID, got.Continuation.CurrentRun.RuntimeOwner.Generation); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE executions SET finalizing=0 WHERE run_id=? AND generation=?", got.Continuation.CurrentRun.RuntimeOwner.RunID, got.Continuation.CurrentRun.RuntimeOwner.Generation)
							return err
						}
					}
					return nil
				}
				readCtx := ctx
				if injury == "canceled" {
					child, cancel := context.WithCancel(ctx)
					readCtx = child
					engine.after = func() error {
						calls++
						if calls == 2 {
							changed = true
							cancel()
						}
						return nil
					}
					defer cancel()
				}
				_, readErr := selectedContinuationRPC(readCtx, s, ac)
				engine.after = nil
				if restore != nil {
					if err = restore(); err != nil {
						return err
					}
				}
				if readErr == nil || !changed || engine.proofs.Load() < before+2 {
					return fmt.Errorf("final fence %s accepted or barrier not reached: %v %v %d", injury, readErr, changed, calls)
				}
				_, err = selectedContinuationRPC(ctx, s, ac)
				return err
			})
			engine = current
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded {
				t.Fatal(run, err)
			}
		})
	}
}
