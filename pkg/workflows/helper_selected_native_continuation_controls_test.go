package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestSelectedNativeContinuationLaterRequiredChildUsage(t *testing.T) {
	checked := false
	e, _, _, req := selectedContinuationFixture(t, "claude-sdk@0.3.334/sonnet46-one-read-child-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if ac.JobID != "accept" || checked {
			_, err := selectedContinuationRPC(ctx, s, ac)
			return err
		}
		checked = true
		var message string
		var raw []byte
		if err := s.store.db.QueryRowContext(ctx, "SELECT id FROM messages WHERE sequence=2").Scan(&message); err != nil {
			return err
		}
		if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key='final'", message).Scan(&raw); err != nil {
			return err
		}
		for _, injury := range []string{"missing", "basis", "final", "complete", "cost-incomplete", "reset"} {
			var usage UsageObservation
			if err := decodeJSONWithNumbers(raw, &usage); err != nil {
				return err
			}
			var err error
			if injury == "missing" {
				_, err = s.store.db.ExecContext(ctx, "DELETE FROM usage_observations WHERE invocation_id=? AND observation_key='final'", message)
			} else {
				switch injury {
				case "basis":
					usage.CounterBasis = "foreign/modelUsage"
				case "final":
					usage.Final = false
				case "complete":
					usage.Complete = false
				case "cost-incomplete":
					usage.CostIncomplete = true
				case "reset":
					usage.CounterReset = true
				}
				changed, marshalErr := json.Marshal(usage)
				if marshalErr != nil {
					return marshalErr
				}
				_, err = s.store.db.ExecContext(ctx, "UPDATE usage_observations SET record=? WHERE invocation_id=? AND observation_key='final'", changed, message)
			}
			if err != nil {
				return err
			}
			// No successful observation at this accepted boundary precedes the
			// injury: the reader must validate the freshly retained later turn.
			out, readErr := selectedContinuationRPC(ctx, s, ac)
			_, restoreErr := s.store.db.ExecContext(context.WithoutCancel(ctx), "INSERT INTO usage_observations(invocation_id,observation_key,record) VALUES(?,'final',?) ON CONFLICT(invocation_id,observation_key) DO UPDATE SET record=excluded.record", message, raw)
			if restoreErr != nil {
				return restoreErr
			}
			if readErr == nil || out != nil {
				return fmt.Errorf("accepted later required-child accounting injury: %s", injury)
			}
		}
		_, err := selectedContinuationRPC(ctx, s, ac)
		return err
	})
	// Initial SCRIPTED race-fixture budget only; never renewed after admission.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal("later required-child accounting", run, err, checked)
	}
}

func TestSelectedNativeContinuationDurableInjuries(t *testing.T) {
	checked := false
	e, _, _, req := selectedContinuationFixture(t, "codex-app-server@0.173.0/local-skill-no-delegation-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		view, engine, err := s.selectedNativeDependencyView(ctx, invocation)
		if err != nil {
			return err
		}
		selection, err := selectNativeContinuationKind(ctx, view, true)
		if err != nil {
			return err
		}
		frame, err := s.selectedNativeContinuationFrame(ctx, view, selection)
		if err != nil {
			return err
		}
		if _, err = s.projectSelectedNativeContinuation(ctx, view, selection, frame, engine, "idle"); err != nil {
			return err
		}
		workerInjuries := map[string]func(*Worker){
			"missing-skill": func(w *Worker) { w.Skill = nil }, "missing-ledger": func(w *Worker) { w.SkillEvidence = nil }, "uncertain": func(w *Worker) { w.SkillTurnUncertain = true }, "active": func(w *Worker) { w.SkillActiveMessageID = "active" }, "exhausted-before-prepare": func(w *Worker) { w.Remaining = 0 }, "changed-session": func(w *Worker) { w.SessionID = "foreign" }, "foreign-source": func(w *Worker) { w.Definition.Bytes = "changed paired journal" }, "skill-resources": func(w *Worker) { w.Skill.Resources = append(w.Skill.Resources, "foreign") }, "failure": func(w *Worker) { w.FailureClass = "uncertain" },
		}
		clone := func() nativeContinuationFrame {
			raw, _ := json.Marshal(frame)
			var copy nativeContinuationFrame
			if err := json.Unmarshal(raw, &copy); err != nil {
				t.Fatal(err)
			}
			return copy
		}
		for name, injure := range workerInjuries {
			copy := clone()
			var w Worker
			if err = decodeJSONWithNumbers(copy["worker"][0].Raw, &w); err != nil {
				return err
			}
			injure(&w)
			copy["worker"][0].Raw, _ = json.Marshal(w)
			copy["worker"][0].Meta = continuationMeta(w.RunID, w.ParentID, w.Role, w.Status)
			if out, err := s.projectSelectedNativeContinuation(ctx, view, selection, copy, engine, "idle"); out != nil || err == nil {
				return fmt.Errorf("worker injury accepted: %s", name)
			}
		}
		for _, kind := range []string{"missing-message", "sequence", "owner", "queued", "child-row", "missing-occurrence"} {
			copy := clone()
			switch kind {
			case "missing-message":
				copy["messages"] = nil
			case "child-row":
				copy["tools"] = append(copy["tools"], nativeContinuationRow{Key: "foreign", Raw: []byte(`{}`)})
			case "missing-occurrence":
				copy["skill_occurrence"] = nil
			default:
				var m WorkerMessage
				_ = decodeJSONWithNumbers(copy["messages"][0].Raw, &m)
				if kind == "sequence" {
					m.Sequence++
				}
				if kind == "owner" {
					m.TaskAttemptID = "foreign"
				}
				if kind == "queued" {
					m.Status = RunStatusQueued
				}
				copy["messages"][0].Raw, _ = json.Marshal(m)
				copy["messages"][0].Meta = continuationMeta(m.WorkerID, m.RequestID, m.Sequence, m.Status)
			}
			if out, err := s.projectSelectedNativeContinuation(ctx, view, selection, copy, engine, "idle"); out != nil || err == nil {
				return fmt.Errorf("history injury accepted: %s", kind)
			}
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if out, err := s.projectSelectedNativeContinuation(canceled, view, selection, frame, engine, "idle"); out != nil || err == nil {
			return fmt.Errorf("canceled projection accepted")
		}
		if out, _, err := s.selectedNativeDependencyView(ctx, &helperInvocation{helperCoordinate(ac), "bindings"}); out != nil || err == nil {
			return fmt.Errorf("bindings phase gained selected continuation")
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, err, checked)
	}
}

func TestSelectedNativeContinuationOriginalChildFinalFence(t *testing.T) {
	checked := false
	var engine *selectedDependencyEngine
	e, _, current, req := selectedContinuationFixture(t, "claude-sdk@0.3.334/sonnet46-one-read-child-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		baseline, err := selectedContinuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		if len(baseline.Children) != 1 {
			return fmt.Errorf("original child is missing")
		}
		changed := false
		calls := 0
		var saved []byte
		var invocation, call string
		engine.after = func() error {
			calls++
			if calls != 2 {
				return nil
			}
			if err := s.store.db.QueryRowContext(ctx, "SELECT invocation_id,call_id,record FROM tool_calls WHERE invocation_id=?", baseline.Continuation.Original.InvocationID).Scan(&invocation, &call, &saved); err != nil {
				return err
			}
			changed = true
			_, err := s.store.db.ExecContext(ctx, "UPDATE tool_calls SET record=? WHERE invocation_id=? AND call_id=?", append([]byte(" \n"), saved...), invocation, call)
			return err
		}
		_, readErr := selectedContinuationRPC(ctx, s, ac)
		engine.after = nil
		if changed {
			if _, err = s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE tool_calls SET record=? WHERE invocation_id=? AND call_id=?", saved, invocation, call); err != nil {
				return err
			}
		}
		if readErr == nil || !changed {
			return fmt.Errorf("changed child raw row accepted or barrier absent: %v/%v", readErr, changed)
		}
		_, err = selectedContinuationRPC(ctx, s, ac)
		return err
	})
	engine = current
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, err, checked)
	}
}
