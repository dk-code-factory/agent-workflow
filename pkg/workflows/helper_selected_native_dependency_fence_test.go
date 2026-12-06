package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSelectedNativeDependencyFinalFence(t *testing.T) {
	for _, injury := range []string{"worker", "message", "attempt", "helper", "new-message", "usage-added", "owner-generation", "admission", "finalizing", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			var engine *selectedDependencyEngine
			e, _, current, req := selectedDependencyFixture(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				got, err := selectedDependencyRead(ctx, s, ac)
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
					case "worker", "message", "attempt", "helper":
						table, key, id := "workers", "id", got.Dependency.Agent
						if injury == "message" {
							table, id = "messages", got.Dependency.InvocationID
						}
						if injury == "attempt" {
							table, id = "attempts", got.Dependency.SelectedAttemptID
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
						if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM messages WHERE id=?", got.Dependency.InvocationID).Scan(&raw); err != nil {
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
						if _, err := s.store.db.ExecContext(ctx, "INSERT INTO usage_observations(invocation_id,observation_key,record) VALUES(?,?,?)", got.Dependency.InvocationID, "concurrent-added", raw); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM usage_observations WHERE invocation_id=? AND observation_key='concurrent-added'", got.Dependency.InvocationID)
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
						request := got.Dependency.CurrentRun.Provenance.AdmissionRequestID()
						if _, err := s.store.db.ExecContext(ctx, "UPDATE admission_requests SET run_id='foreign' WHERE request_id=?", request); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE admission_requests SET run_id=? WHERE request_id=?", got.Dependency.CurrentRun.RootRunID, request)
							return err
						}
					case "finalizing":
						if _, err := s.store.db.ExecContext(ctx, "UPDATE executions SET finalizing=1 WHERE run_id=? AND generation=?", got.Dependency.CurrentRun.RuntimeOwner.RunID, got.Dependency.CurrentRun.RuntimeOwner.Generation); err != nil {
							return err
						}
						restore = func() error {
							_, err := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE executions SET finalizing=0 WHERE run_id=? AND generation=?", got.Dependency.CurrentRun.RuntimeOwner.RunID, got.Dependency.CurrentRun.RuntimeOwner.Generation)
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
				_, readErr := selectedDependencyRead(readCtx, s, ac)
				engine.after = nil
				if restore != nil {
					if err = restore(); err != nil {
						return err
					}
				}
				if readErr == nil || !changed || engine.proofs.Load() < before+2 {
					return fmt.Errorf("final fence %s accepted or barrier not reached: %v %v %d", injury, readErr, changed, calls)
				}
				_, err = selectedDependencyRead(ctx, s, ac)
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

func TestSelectedNativeDependencyBoundsAndCompatibility(t *testing.T) {
	t.Run("zero-remaining-and-closed", func(t *testing.T) {
		runSelectedDependencyCase(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
			got, err := selectedDependencyRead(ctx, s, ac)
			if err != nil {
				return err
			}
			if err = s.executor.Workers.Interrupt(ctx, got.Dependency.CurrentRun.RootRunID, got.Dependency.Agent, true); err != nil {
				return err
			}
			var original []byte
			if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=?", got.Dependency.Agent).Scan(&original); err != nil {
				return err
			}
			var worker Worker
			if err = decodeJSONWithNumbers(original, &worker); err != nil {
				return err
			}
			worker.Remaining = 0
			raw, _ := json.Marshal(worker)
			if _, err = s.store.db.ExecContext(ctx, "UPDATE workers SET record=? WHERE id=?", raw, worker.ID); err != nil {
				return err
			}
			got, err = selectedDependencyRead(ctx, s, ac)
			if err != nil || got.Dependency.Worker.RemainingTurns != 0 || got.Dependency.Worker.Status != "closed" {
				return fmt.Errorf("closed zero allowance not observed: %+v %v", got, err)
			}
			return nil
		})
	})
	t.Run("maximum-ledger", func(t *testing.T) {
		runSelectedDependencyCase(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
			got, err := selectedDependencyRead(ctx, s, ac)
			if err != nil {
				return err
			}
			var raw []byte
			if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=?", got.Dependency.Agent).Scan(&raw); err != nil {
				return err
			}
			var worker Worker
			if err = decodeJSONWithNumbers(raw, &worker); err != nil {
				return err
			}
			ledger := worker.SkillEvidence
			for len(ledger.Observations) < MaxSkillObservations {
				o := ledger.Observations[0]
				o.Key = fmt.Sprintf("wide-%03d", len(ledger.Observations))
				o.Raw = json.RawMessage(`{"retained_scripted_padding":"` + strings.Repeat("x", 32000) + `"}`)
				if err = ledger.Observe(worker.Skill, o); err != nil {
					return err
				}
			}
			ledgerBytes, _ := json.Marshal(ledger)
			if len(ledgerBytes) < 4_000_000 {
				return fmt.Errorf("ledger not near original4MiB: %d", len(ledgerBytes))
			}
			if err = ledger.Observe(worker.Skill, SkillObservation{Key: "overflow", Kind: "consumption", SessionID: worker.SessionID, TurnID: "turn", Name: worker.Skill.Binding.Name, Arguments: worker.Skill.Arguments, BodySHA256: ledger.Observations[0].BodySHA256, Raw: json.RawMessage(`{}`)}); err == nil {
				return fmt.Errorf("129th observation accepted")
			}
			raw, _ = json.Marshal(worker)
			if _, err = s.store.db.ExecContext(ctx, "UPDATE workers SET record=? WHERE id=?", raw, worker.ID); err != nil {
				return err
			}
			got, err = selectedDependencyRead(ctx, s, ac)
			if err != nil {
				return err
			}
			response, _ := json.Marshal(got)
			if len(response) > 1<<20 || got.Evidence.ObservationCount != MaxSkillObservations || strings.Contains(string(response), "retained_scripted_padding") {
				return fmt.Errorf("raw or oversized evidence returned %d", len(response))
			}
			return nil
		})
	})
	t.Run("ordinary-skillnil-refused-only-new-route", func(t *testing.T) {
		e, _, _, _, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
			if _, err := selectedDependencyRead(ctx, s, ac); err == nil {
				return fmt.Errorf("ordinary task acquired selected proof")
			}
			d, revoke, err := s.capability(ctx, "execute", ac)
			if err != nil {
				return err
			}
			defer revoke()
			for _, body := range []string{nativeDependencyQuery, nativeDependencyV2Query} {
				code, raw, err := nativeDependencyRPC(ctx, s, d.Token, body)
				if err != nil || code != 200 {
					return fmt.Errorf("ordinary compatibility %d %s %v", code, raw, err)
				}
			}
			return nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		run, err := e.Run(ctx, req)
		if err != nil || run == nil || run.Status != RunStatusSucceeded {
			t.Fatal(run, err)
		}
	})
}

func TestSelectedNativeDependencyFinalFenceChildRows(t *testing.T) {
	for _, injury := range []string{"tool-raw", "tool-remove", "usage-raw", "usage-remove"} {
		t.Run(injury, func(t *testing.T) {
			var engine *selectedDependencyEngine
			e, _, current, req := selectedDependencyFixture(t, selectedChildProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				got, err := selectedDependencyRead(ctx, s, ac)
				if err != nil {
					return err
				}
				count := 0
				changed := false
				var restore func() error
				engine.after = func() error {
					count++
					if count != 2 {
						return nil
					}
					changed = true
					var raw []byte
					if strings.HasPrefix(injury, "tool") {
						var tool ToolCallRecord
						if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM tool_calls WHERE invocation_id=?", got.Dependency.InvocationID).Scan(&raw); err != nil {
							return err
						}
						if err := decodeJSONWithNumbers(raw, &tool); err != nil {
							return err
						}
						if injury == "tool-remove" {
							if _, err := s.store.db.ExecContext(ctx, "DELETE FROM tool_calls WHERE invocation_id=?", got.Dependency.InvocationID); err != nil {
								return err
							}
							restore = func() error {
								_, err := s.store.db.ExecContext(ctx, "INSERT INTO tool_calls VALUES(?,?,?,?,?,?,?,?,?)", tool.RunID, tool.Generation, tool.InvocationID, tool.CallID, tool.Server, tool.Tool, tool.ArgumentFingerprint, tool.Status, raw)
								return err
							}
						} else {
							if _, err := s.store.db.ExecContext(ctx, "UPDATE tool_calls SET record=? WHERE invocation_id=?", append([]byte(" \n"), raw...), got.Dependency.InvocationID); err != nil {
								return err
							}
							restore = func() error {
								_, err := s.store.db.ExecContext(ctx, "UPDATE tool_calls SET record=? WHERE invocation_id=?", raw, got.Dependency.InvocationID)
								return err
							}
						}
					} else {
						if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key='final'", got.Dependency.InvocationID).Scan(&raw); err != nil {
							return err
						}
						if injury == "usage-remove" {
							if _, err := s.store.db.ExecContext(ctx, "DELETE FROM usage_observations WHERE invocation_id=? AND observation_key='final'", got.Dependency.InvocationID); err != nil {
								return err
							}
							restore = func() error {
								_, err := s.store.db.ExecContext(ctx, "INSERT INTO usage_observations(invocation_id,observation_key,record) VALUES(?,'final',?)", got.Dependency.InvocationID, raw)
								return err
							}
						} else {
							if _, err := s.store.db.ExecContext(ctx, "UPDATE usage_observations SET record=? WHERE invocation_id=? AND observation_key='final'", append([]byte(" \n"), raw...), got.Dependency.InvocationID); err != nil {
								return err
							}
							restore = func() error {
								_, err := s.store.db.ExecContext(ctx, "UPDATE usage_observations SET record=? WHERE invocation_id=? AND observation_key='final'", raw, got.Dependency.InvocationID)
								return err
							}
						}
					}
					return nil
				}
				_, readErr := selectedDependencyRead(ctx, s, ac)
				engine.after = nil
				if restore != nil {
					if err = restore(); err != nil {
						return err
					}
				}
				if readErr == nil || !changed {
					return fmt.Errorf("child row final fence %s accepted or barrier missed", injury)
				}
				_, err = selectedDependencyRead(ctx, s, ac)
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
