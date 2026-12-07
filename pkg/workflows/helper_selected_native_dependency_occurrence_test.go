package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSelectedNativeDependencyOriginalOccurrence(t *testing.T) {
	for _, catalog := range []bool{false, true} {
		t.Run(fmt.Sprintf("catalog=%t", catalog), func(t *testing.T) {
			e, _, _, req := selectedDependencyFixture(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				got, err := selectedDependencyRead(ctx, s, ac)
				if err != nil {
					return err
				}
				var run, key string
				var original []byte
				if err = s.store.db.QueryRowContext(ctx, "SELECT run_id,job_id,record FROM iteration_plans WHERE substr(job_id,1,?)=?", len(skillOccurrencePrefix), skillOccurrencePrefix).Scan(&run, &key, &original); err != nil {
					return err
				}
				var plan IterationPlan
				if err = decodeJSONWithNumbers(original, &plan); err != nil {
					return err
				}
				occurrence, err := decodeSkillOccurrence(plan)
				if err != nil || actionHash(occurrence.Skill) != got.Skill.Identity || plan.JobID != skillOccurrencePrefix+actionHash([]any{"native", "review", 1}) {
					return fmt.Errorf("actual original pin absent: %v", err)
				}
				if catalog && occurrence.Skill.Occurrence == "" {
					return fmt.Errorf("catalog did not reach late occurrence binding")
				}
				foreign := &Run{ID: randomID(), WorkflowRef: "workflows/unrelated-fixture.yml", Status: RunStatusQueued}
				if err = s.store.Admit(ctx, foreign, Snapshot{}); err != nil {
					return err
				}
				for _, injury := range []string{"missing", "sql-key", "sql-run", "record-run", "record-key", "fingerprint", "skill", "definition", "item"} {
					changed := plan
					changed.Items = append([]IterationPlanItem(nil), plan.Items...)
					changed.Items[0].Inputs = cloneJSONMap(plan.Items[0].Inputs)
					switch injury {
					case "missing":
						_, err = s.store.db.ExecContext(ctx, "DELETE FROM iteration_plans WHERE run_id=? AND job_id=?", run, key)
					case "sql-key":
						_, err = s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET job_id='foreign-pin-key' WHERE run_id=? AND job_id=?", run, key)
					case "sql-run":
						_, err = s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET run_id=? WHERE run_id=? AND job_id=?", foreign.ID, run, key)
					case "record-run":
						changed.RunID = "foreign"
					case "record-key":
						changed.JobID = "foreign"
					case "fingerprint":
						changed.Fingerprint = strings.Repeat("f", 64)
					case "skill":
						v := changed.Items[0].Inputs["skill"].(map[string]any)
						v["arguments"] = "foreign"
					case "definition":
						v := changed.Items[0].Inputs["definition"].(map[string]any)
						v["bytes"] = "foreign"
					case "item":
						changed.Items[0].Number = 2
					}
					if err != nil {
						return err
					}
					if injury != "missing" && injury != "sql-key" && injury != "sql-run" {
						raw, _ := json.Marshal(changed)
						_, err = s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET record=? WHERE run_id=? AND job_id=?", raw, run, key)
						if err != nil {
							return err
						}
					}
					_, readErr := selectedDependencyRead(ctx, s, ac)
					switch injury {
					case "missing":
						_, err = s.store.db.ExecContext(ctx, "INSERT INTO iteration_plans(run_id,job_id,record) VALUES(?,?,?)", run, key, original)
					case "sql-key":
						_, err = s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET job_id=? WHERE run_id=? AND job_id='foreign-pin-key'", key, run)
					case "sql-run":
						_, err = s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET run_id=? WHERE run_id=? AND job_id=?", run, foreign.ID, key)
					default:
						_, err = s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET record=? WHERE run_id=? AND job_id=?", original, run, key)
					}
					if err != nil {
						return err
					}
					if readErr == nil {
						return fmt.Errorf("pin injury %s accepted", injury)
					}
					if _, err = selectedDependencyRead(ctx, s, ac); err != nil {
						return fmt.Errorf("pin restore %s: %w", injury, err)
					}
				}
				// An unrelated unreferenced fixture journal row is not selected evidence or
				// a global absence requirement. No authored-child credit is claimed here.
				unrelated := IterationPlan{RunID: run, JobID: "unrelated-fixture-plan", Fingerprint: "unrelated", Items: []IterationPlanItem{{Key: "one", Number: 1, Inputs: map[string]any{}}}}
				if err = s.store.PinIteration(ctx, unrelated); err != nil {
					return err
				}
				_, err = selectedDependencyRead(ctx, s, ac)
				return err
			}, catalog)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded {
				t.Fatal(run, err)
			}
		})
	}
}

func TestSelectedNativeDependencyOccurrenceFinalFence(t *testing.T) {
	for _, injury := range []string{"raw", "remove"} {
		t.Run(injury, func(t *testing.T) {
			var engine *selectedDependencyEngine
			e, _, current, req := selectedDependencyFixture(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				if _, err := selectedDependencyRead(ctx, s, ac); err != nil {
					return err
				}
				var run, key string
				var original []byte
				if err := s.store.db.QueryRowContext(ctx, "SELECT run_id,job_id,record FROM iteration_plans WHERE substr(job_id,1,?)=?", len(skillOccurrencePrefix), skillOccurrencePrefix).Scan(&run, &key, &original); err != nil {
					return err
				}
				count := 0
				changed := false
				engine.after = func() error {
					count++
					if count != 2 {
						return nil
					}
					changed = true
					if injury == "remove" {
						_, err := s.store.db.ExecContext(ctx, "DELETE FROM iteration_plans WHERE run_id=? AND job_id=?", run, key)
						return err
					}
					_, err := s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET record=? WHERE run_id=? AND job_id=?", append([]byte(" \n"), original...), run, key)
					return err
				}
				_, readErr := selectedDependencyRead(ctx, s, ac)
				engine.after = nil
				var err error
				if injury == "remove" {
					_, err = s.store.db.ExecContext(ctx, "INSERT INTO iteration_plans(run_id,job_id,record) VALUES(?,?,?)", run, key, original)
				} else {
					_, err = s.store.db.ExecContext(ctx, "UPDATE iteration_plans SET record=? WHERE run_id=? AND job_id=?", original, run, key)
				}
				if err != nil {
					return err
				}
				if readErr == nil || !changed {
					return fmt.Errorf("changed pin escaped final fence %s %v", injury, readErr)
				}
				_, err = selectedDependencyRead(ctx, s, ac)
				return err
			}, true)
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
