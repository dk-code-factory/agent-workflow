package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const selectedCodexProfile = "codex-app-server@0.173.0/local-skill-no-delegation-v1"
const selectedChildProfile = "claude-sdk@0.3.334/sonnet46-one-read-child-v1"

func runSelectedDependencyCase(t *testing.T, profile string, inspect func(context.Context, *taskStateService, ActionContext) error) {
	t.Helper()
	e, _, _, req := selectedDependencyFixture(t, profile, inspect)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded {
		t.Fatal(run, err)
	}
}

func selectedDependencyRead(ctx context.Context, s *taskStateService, ac ActionContext) (*HelperSelectedNativeDependencyEvidence, error) {
	d, revoke, err := s.capability(ctx, "execute", ac)
	if err != nil {
		return nil, err
	}
	defer revoke()
	code, raw, err := nativeDependencyRPC(ctx, s, d.Token, selectedNativeQueryBody)
	if err != nil || code != 200 {
		return nil, fmt.Errorf("selected read: %d %s %v", code, raw, err)
	}
	var out HelperSelectedNativeDependencyEvidence
	return &out, json.Unmarshal(raw, &out)
}

// Mutate actual durable record bytes, assert the changed bytes reached SQLite,
// then restore exactly. The reader must reject each injury independently.
func selectedRecordInjury(ctx context.Context, s *taskStateService, ac ActionContext, table, id string, change func(map[string]any)) error {
	var original []byte
	if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM "+table+" WHERE id=?", id).Scan(&original); err != nil {
		return err
	}
	var value map[string]any
	if err := decodeJSONWithNumbers(original, &value); err != nil {
		return err
	}
	change(value)
	changed, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if string(changed) == string(original) {
		return fmt.Errorf("injury did not alter %s", table)
	}
	if _, err = s.store.db.ExecContext(ctx, "UPDATE "+table+" SET record=? WHERE id=?", changed, id); err != nil {
		return err
	}
	var actual []byte
	if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM "+table+" WHERE id=?", id).Scan(&actual); err != nil || string(actual) != string(changed) {
		return fmt.Errorf("injury not persisted: %v", err)
	}
	_, readErr := selectedDependencyRead(ctx, s, ac)
	_, restoreErr := s.store.db.ExecContext(ctx, "UPDATE "+table+" SET record=? WHERE id=?", original, id)
	if readErr == nil {
		return fmt.Errorf("selected reader accepted injured %s", table)
	}
	if restoreErr != nil {
		return restoreErr
	}
	_, err = selectedDependencyRead(ctx, s, ac)
	return err
}

func TestSelectedNativeDependencyEvidenceInjuries(t *testing.T) {
	for _, injury := range []string{"report-only", "plan", "session", "kind", "uncertain", "active", "arguments", "entry", "profile", "definition", "remaining-negative", "remaining-increase", "foreign-role", "prompt", "input-token", "output", "unsafe", "sequence", "generation"} {
		t.Run(injury, func(t *testing.T) {
			runSelectedDependencyCase(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				got, err := selectedDependencyRead(ctx, s, ac)
				if err != nil {
					return err
				}
				table, id := "workers", got.Dependency.Agent
				if strings.Contains(" prompt input-token output unsafe sequence generation ", " "+injury+" ") {
					table, id = "messages", got.Dependency.InvocationID
				}
				return selectedRecordInjury(ctx, s, ac, table, id, func(v map[string]any) {
					switch injury {
					case "report-only":
						v["skill_evidence"] = nil
					case "plan":
						v["skill_evidence"].(map[string]any)["plan_id"] = "foreign"
					case "session":
						v["skill_evidence"].(map[string]any)["observations"].([]any)[0].(map[string]any)["session_id"] = "foreign"
					case "kind":
						v["skill_evidence"].(map[string]any)["observations"].([]any)[0].(map[string]any)["kind"] = "model-report"
					case "uncertain":
						v["skill_turn_uncertain"] = true
					case "active":
						v["skill_active_message_id"] = got.Dependency.InvocationID
					case "arguments":
						v["skill"].(map[string]any)["arguments"] = "foreign"
					case "entry":
						v["skill"].(map[string]any)["binding"].(map[string]any)["entry"] = "foreign/SKILL.md"
					case "profile":
						v["skill"].(map[string]any)["profile"] = "foreign-profile"
					case "definition":
						v["agent_definition"].(map[string]any)["bytes"] = "foreign definition"
					case "foreign-role":
						v["role"] = "foreign-runtime-role"
					case "remaining-negative":
						v["remaining_turns"] = -1
					case "remaining-increase":
						v["remaining_turns"] = 999
					case "prompt":
						v["prompt"] = "foreign prompt"
					case "input-token":
						v["input"] = map[string]any{"exact": json.Number("9007199254740993.0")}
					case "output":
						v["output"] = map[string]any{"format": "text"}
					case "unsafe":
						v["unsafe_failure_class"] = "uncertain"
					case "sequence":
						v["sequence"] = 2
					case "generation":
						v["execution_generation"] = 0
					}
				})
			})
		})
	}
}

func TestSelectedNativeDependencyRequiredChild(t *testing.T) {
	runSelectedDependencyCase(t, selectedChildProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		got, err := selectedDependencyRead(ctx, s, ac)
		if err != nil {
			return err
		}
		if len(got.Children) != 1 || !got.Children[0].Complete || got.Children[0].InvocationID != got.Dependency.InvocationID || got.Children[0].Status != "completed" {
			return fmt.Errorf("missing actual completed child: %+v", got.Children)
		}
		for _, kind := range []string{"permit", "start", "stop", "message", "result", "parent_terminal"} {
			if err = selectedRecordInjury(ctx, s, ac, "workers", got.Dependency.Agent, func(v map[string]any) {
				ledger := v["skill_evidence"].(map[string]any)
				old := ledger["children"].([]any)
				filtered := []any{}
				for _, item := range old {
					if item.(map[string]any)["kind"] != kind {
						filtered = append(filtered, item)
					}
				}
				ledger["children"] = filtered
			}); err != nil {
				return fmt.Errorf("child %s: %w", kind, err)
			}
		}
		// The completed tool row and final accounting must independently survive.
		for _, column := range []string{"status", "fingerprint"} {
			var old string
			if err = s.store.db.QueryRowContext(ctx, "SELECT "+column+" FROM tool_calls WHERE invocation_id=?", got.Dependency.InvocationID).Scan(&old); err != nil {
				return err
			}
			if _, err = s.store.db.ExecContext(ctx, "UPDATE tool_calls SET "+column+"='foreign' WHERE invocation_id=?", got.Dependency.InvocationID); err != nil {
				return err
			}
			_, readErr := selectedDependencyRead(ctx, s, ac)
			_, restoreErr := s.store.db.ExecContext(ctx, "UPDATE tool_calls SET "+column+"=? WHERE invocation_id=?", old, got.Dependency.InvocationID)
			if readErr == nil || restoreErr != nil {
				return fmt.Errorf("child tool SQL %s accepted: %v", column, restoreErr)
			}
		}
		var original []byte
		if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key='final'", got.Dependency.InvocationID).Scan(&original); err != nil {
			return err
		}
		var usage UsageObservation
		if err = decodeJSONWithNumbers(original, &usage); err != nil {
			return err
		}
		usage.CounterReset = true
		raw, _ := json.Marshal(usage)
		if _, err = s.store.db.ExecContext(ctx, "UPDATE usage_observations SET record=? WHERE invocation_id=? AND observation_key='final'", raw, got.Dependency.InvocationID); err != nil {
			return err
		}
		_, readErr := selectedDependencyRead(ctx, s, ac)
		_, restoreErr := s.store.db.ExecContext(ctx, "UPDATE usage_observations SET record=? WHERE invocation_id=? AND observation_key='final'", original, got.Dependency.InvocationID)
		if readErr == nil || restoreErr != nil {
			return fmt.Errorf("child incomplete accounting accepted: %v", restoreErr)
		}
		_, err = selectedDependencyRead(ctx, s, ac)
		return err
	})
}

func TestSelectedNativeDependencyInitialScopeAndAliases(t *testing.T) {
	t.Run("request-and-bindings", func(t *testing.T) {
		runSelectedDependencyCase(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
			d, revoke, err := s.capability(ctx, "execute", ac)
			if err != nil {
				return err
			}
			defer revoke()
			for _, body := range []string{`{"operation":"get_current_selected_native_dependency_v1","worker":"foreign"}`, `{"operation":"get_current_selected_native_dependency_v1","operation":"get_current_selected_native_dependency_v1"}`, `{"Operation":"get_current_selected_native_dependency_v1"}`, selectedNativeQueryBody + `{}`} {
				code, raw, err := nativeDependencyRPC(ctx, s, d.Token, body)
				if err != nil || code != 400 {
					return fmt.Errorf("request accepted %d %s %v", code, raw, err)
				}
			}
			binding, close, err := s.capability(ctx, "bindings", ac)
			if err != nil {
				return err
			}
			defer close()
			code, raw, err := nativeDependencyRPC(ctx, s, binding.Token, selectedNativeQueryBody)
			if err != nil || code != 409 {
				return fmt.Errorf("unadmitted phase accepted %d %s %v", code, raw, err)
			}
			return nil
		})
	})
	t.Run("later-message", func(t *testing.T) {
		runSelectedDependencyCase(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
			got, err := selectedDependencyRead(ctx, s, ac)
			if err != nil {
				return err
			}
			var raw []byte
			if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM messages WHERE id=?", got.Dependency.InvocationID).Scan(&raw); err != nil {
				return err
			}
			var message WorkerMessage
			if err = decodeJSONWithNumbers(raw, &message); err != nil {
				return err
			}
			message.ID = "foreign-later-message"
			message.RequestID = "later"
			message.Sequence = 2
			raw, _ = json.Marshal(message)
			if _, err = s.store.db.ExecContext(ctx, "INSERT INTO messages(id,worker_id,request_id,sequence,status,record) VALUES(?,?,?,?,?,?)", message.ID, message.WorkerID, message.RequestID, message.Sequence, message.Status, raw); err != nil {
				return err
			}
			_, readErr := selectedDependencyRead(ctx, s, ac)
			if _, err = s.store.db.ExecContext(ctx, "DELETE FROM messages WHERE id=?", message.ID); err != nil {
				return err
			}
			if readErr == nil {
				return fmt.Errorf("later message accepted")
			}
			return nil
		})
	})
	t.Run("actual-lost-completion-alias", func(t *testing.T) {
		var got *HelperSelectedNativeDependencyEvidence
		e, store, _, req := selectedDependencyFixture(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
			var err error
			got, err = selectedDependencyRead(ctx, s, ac)
			return err
		})
		if _, err := store.db.Exec(`CREATE TRIGGER selected_lost_completion BEFORE UPDATE OF status ON attempts WHEN OLD.step_id='review' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'scripted lost original selected completion'); END`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		run, err := e.Run(ctx, req)
		if err == nil || run == nil || got != nil {
			t.Fatal("missing original completion loss", run, err)
		}
		var originalPin []byte
		if err = store.db.QueryRowContext(ctx, "SELECT record FROM iteration_plans WHERE run_id=? AND job_id=?", run.ID, skillOccurrencePrefix+actionHash([]any{"native", "review", 1})).Scan(&originalPin); err != nil {
			t.Fatal(err)
		}
		if _, err = store.db.Exec("DROP TRIGGER selected_lost_completion"); err != nil {
			t.Fatal(err)
		}
		resumed, err := e.Resume(ctx, run.ID, nil, true)
		if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || got == nil || got.Dependency.SelectedAttemptID == got.Dependency.MessageOwnerAttemptID {
			t.Fatal(resumed, err, got)
		}
		var afterPin []byte
		if err = store.db.QueryRowContext(ctx, "SELECT record FROM iteration_plans WHERE run_id=? AND job_id=?", run.ID, skillOccurrencePrefix+actionHash([]any{"native", "review", 1})).Scan(&afterPin); err != nil || string(afterPin) != string(originalPin) {
			t.Fatal("recovery rewrote original selected pin", err)
		}
	})
}

func TestSelectedNativeDependencySiblingsRemainUnselected(t *testing.T) {
	observed := false
	e, store, _, req := selectedDependencyFixture(t, selectedCodexProfile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		got, err := selectedDependencyRead(ctx, s, ac)
		if err != nil {
			return err
		}
		if !strings.Contains(got.Dependency.Coordinate, "/jobs/native/steps/review") {
			return fmt.Errorf("wrong original producer selected")
		}
		observed = true
		return nil
	}, false, true)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !observed {
		t.Fatal(run, err, observed)
	}
	workers, err := e.Workers.List(ctx, run.ID)
	if err != nil || len(workers) != 3 {
		t.Fatal(workers, err)
	}
	selected := 0
	for _, worker := range workers {
		if worker.Skill != nil {
			selected++
			continue
		}
		if worker.SkillEvidence != nil || len(worker.SkillChildPermits) != 0 || worker.SkillTurnUncertain || worker.SkillActiveMessageID != "" {
			t.Fatal("ordinary sibling/verifier acquired selected evidence", worker)
		}
	}
	if selected != 1 {
		t.Fatal("selected registration escaped its actual occurrence", selected)
	}
	var messages int
	if err = store.db.QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&messages); err != nil || messages != 3 {
		t.Fatal(messages, err)
	}
}

func TestSelectedNativeDependencyAdmittedRuntimeAlias(t *testing.T) {
	for _, profile := range []string{selectedCodexProfile, "claude-sdk@0.3.334/local-skill-v1"} {
		t.Run(profile, func(t *testing.T) {
			e, _, engine, req := selectedDependencyFixture(t, profile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				got, err := selectedDependencyRead(ctx, s, ac)
				if err != nil {
					return err
				}
				if got.Skill.Profile != profile || s.executor.nativeRole() != "actual-selected-runtime" {
					return fmt.Errorf("actual runtime alias lost")
				}
				return nil
			})
			engine.role = "actual-selected-runtime"
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded {
				t.Fatal(run, err)
			}
		})
	}
}
