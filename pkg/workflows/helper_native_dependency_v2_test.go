package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const nativeDependencyV2Query = `{"operation":"get_current_native_dependency_v2"}`

func TestHelperNativeDependencyV2OriginalDeliveryAndV1Compatibility(t *testing.T) {
	e, _, engine, boundary, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
			d, revoke, err := s.capability(ctx, phase, ac)
			if err != nil {
				return err
			}
			code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query)
			if err != nil || code != http.StatusOK {
				revoke()
				return fmt.Errorf("v2 %s: %d %s %v", phase, code, raw, err)
			}
			var got HelperNativeDependencyEvidenceV2
			if err = json.Unmarshal(raw, &got); err != nil {
				revoke()
				return err
			}
			current, err := s.store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), phase})
			if err != nil {
				revoke()
				return err
			}
			bound, err := s.store.ReadNativePlanExecution(ctx, current.RootRunID, current.NativePlanIdentity)
			if err != nil {
				revoke()
				return err
			}
			selected, _, err := s.helperNativeAttempt(ctx, current, bound.Capture)
			if err != nil {
				revoke()
				return err
			}
			worker, err := (&WorkerManager{Store: s.store}).Get(ctx, current.RootRunID, selected.AgentTask.Reference)
			if err != nil {
				revoke()
				return err
			}
			input, _ := json.Marshal(selected.AgentTask.Input.Input)
			output, _ := json.Marshal(selected.AgentTask.Input.Output)
			if got.Version != 2 || got.Kind != "helper-native-dependency-v2" || got.ExecutionAuthority != "none" || got.CurrentRun.Phase != phase ||
				got.SelectedAttemptID != got.AttemptID || got.MessageOwnerAttemptID != got.TaskAttemptID || got.AttemptID != selected.ID ||
				got.Message.Sequence != 1 || got.Message.Generation != current.RuntimeOwner.Generation || got.Message.Status != RunStatusSucceeded ||
				got.Worker.TaskTurns != 3 || got.Worker.RemainingTurns != worker.Remaining || got.Worker.Status != worker.Status ||
				got.PromptSHA256 != helperNativeSHA(append([]byte("helper-native-dependency-prompt-v2\x00"), []byte(agentTaskOutputPrompt("Inspect", selected.AgentTask.Input.Output))...)) ||
				got.InputSHA256 != helperNativeSHA(append([]byte("helper-native-dependency-task-input-v2\x00"), input...)) ||
				got.OutputSHA256 != helperNativeSHA(append([]byte("helper-native-dependency-output-contract-v2\x00"), output...)) {
				revoke()
				return fmt.Errorf("v2 differs from original retained dispatch: %s", raw)
			}
			if string(input) != `{"exact":9007199254740993}` || string(output) != `{"format":"json","schema":{"type":"object"}}` {
				revoke()
				return fmt.Errorf("typed input/output serialization drift: %s %s", input, output)
			}
			// The original v1 request and evidence remain byte-equivalent after a
			// successful v2 read; no projection fields leak into its closed wire.
			code, v1, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery)
			got.Version, got.Kind = 1, "helper-native-dependency-v1"
			want, _ := json.Marshal(got.HelperNativeDependencyEvidence)
			if err != nil || code != 200 || !JSONValuesEqual(json.RawMessage(v1), json.RawMessage(want)) {
				revoke()
				return fmt.Errorf("v1 compatibility: %d %s %s %v", code, v1, want, err)
			}
			revoke()
			if code, _, err = nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query); err != nil || code != 401 {
				return fmt.Errorf("revoked v2 capability: %d %v", code, err)
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != 1 || len(engine.target.requests) != 1 {
		t.Fatal(run, err, boundary.calls)
	}
}

func TestHelperNativeDependencyV2DeliveryInjuriesAndClosedRequest(t *testing.T) {
	e, _, engine, _, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		for _, body := range []string{`{"operation":"get_current_native_dependency_v2","run_id":"foreign"}`, `{"operation":"get_current_native_dependency_v2","component":{}}`, `{"operation":"get_current_native_dependency_v2","operation":"get_current_native_dependency_v2"}`, `{"Operation":"get_current_native_dependency_v2"}`, nativeDependencyV2Query + `{}`} {
			if code, raw, err := nativeDependencyRPC(ctx, s, d.Token, body); err != nil || code != 400 {
				return fmt.Errorf("open v2 request: %d %s %v", code, raw, err)
			}
		}
		var messageID, workerID string
		if err = s.store.db.QueryRowContext(ctx, "SELECT id,worker_id FROM messages").Scan(&messageID, &workerID); err != nil {
			return err
		}
		for _, injury := range []string{"prompt", "input", "input-numeric-token", "output", "sequence", "generation-zero", "generation-negative", "message-status", "remaining-negative", "remaining-increase", "owner-alias"} {
			table, id := "messages", messageID
			if strings.HasPrefix(injury, "remaining") {
				table, id = "workers", workerID
			}
			var original []byte
			if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM "+table+" WHERE id=?", id).Scan(&original); err != nil {
				return err
			}
			var changed map[string]any
			if err = decodeJSONWithNumbers(original, &changed); err != nil {
				return err
			}
			switch injury {
			case "prompt":
				changed["prompt"] = "wrong original prompt"
			case "input":
				changed["input"] = map[string]any{"exact": json.Number("9007199254740992")}
			case "input-numeric-token":
				changed["input"] = map[string]any{"exact": json.Number("9007199254740993.0")}
			case "output":
				changed["output"] = map[string]any{"format": "text"}
			case "sequence":
				changed["sequence"] = 0
			case "generation-zero":
				changed["execution_generation"] = 0
			case "generation-negative":
				changed["execution_generation"] = -1
			case "message-status":
				changed["status"] = RunStatusRunning
			case "remaining-negative":
				changed["remaining_turns"] = -1
			case "remaining-increase":
				changed["remaining_turns"] = 4
			case "owner-alias":
				changed["task_attempt_id"] = "nonexistent-owner"
			}
			raw, _ := json.Marshal(changed)
			if _, err = s.store.db.ExecContext(ctx, "UPDATE "+table+" SET record=? WHERE id=?", raw, id); err != nil {
				return err
			}
			code, result, readErr := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query)
			if _, err = s.store.db.ExecContext(ctx, "UPDATE "+table+" SET record=? WHERE id=?", original, id); err != nil {
				return err
			}
			if readErr != nil || code != 409 {
				return fmt.Errorf("v2 injury %s: %d %s %v", injury, code, result, readErr)
			}
			if code, raw, err = nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query); err != nil || code != 200 {
				return fmt.Errorf("v2 injury restoration: %d %s %v", code, raw, err)
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || len(engine.target.requests) != 1 {
		t.Fatal(run, err)
	}
}

func TestHelperNativeDependencyV2LostNativeCompletionPreservesMessageOwner(t *testing.T) {
	var proof HelperNativeDependencyEvidenceV2
	e, store, engine, _, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query)
		if err != nil || code != 200 {
			return fmt.Errorf("recovered v2: %d %s %v", code, raw, err)
		}
		return json.Unmarshal(raw, &proof)
	})
	if _, err := store.db.Exec(`CREATE TRIGGER dependency_v2_lost_completion BEFORE UPDATE OF status ON attempts WHEN OLD.step_id='review' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'fixture lost native completion'); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err == nil || run == nil || proof.HelperNativeDependencyEvidence != nil {
		t.Fatal("missing original native completion fault", run, err)
	}
	if _, err = store.db.Exec("DROP TRIGGER dependency_v2_lost_completion"); err != nil {
		t.Fatal(err)
	}
	resumed, err := e.Resume(ctx, run.ID, nil, true)
	if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || proof.HelperNativeDependencyEvidence == nil || proof.Version != 2 || proof.SelectedAttemptID == proof.MessageOwnerAttemptID || len(engine.target.requests) != 1 {
		t.Fatal(resumed, err, proof, len(engine.target.requests))
	}
	if proof.SelectedAttemptID != proof.AttemptID || proof.MessageOwnerAttemptID != proof.TaskAttemptID || proof.Message.Generation >= proof.CurrentRun.RuntimeOwner.Generation {
		t.Fatal("historical message generation or alias rewritten", proof)
	}
	var owner Attempt
	var raw []byte
	if err = store.db.QueryRow("SELECT record FROM attempts WHERE id=?", proof.MessageOwnerAttemptID).Scan(&raw); err != nil || decodeJSONWithNumbers(raw, &owner) != nil || owner.Status != RunStatusRunning {
		t.Fatal("original incomplete physical attempt was rewritten", owner, err)
	}
}

func TestHelperNativeDependencyV2FinalOwnerFenceCancellationAndReadOnlyCounts(t *testing.T) {
	var verifier *nativeDependencyReadEngine
	e, _, engine, _, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		counts := func() ([]int, error) {
			var out []int
			for _, table := range []string{"events", "task_groups", "attempts", "workers", "messages", "action_attempts"} {
				var n int
				if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
					return nil, err
				}
				out = append(out, n)
			}
			return out, nil
		}
		before, err := counts()
		if err != nil {
			return err
		}
		calls := 0
		verifier.afterVerify = func() error { calls++; return nil }
		code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query)
		verifier.afterVerify = nil
		if err != nil || code != 200 || calls < 2 {
			return fmt.Errorf("v2 original final fence baseline: %d %s %v (%d)", code, raw, err, calls)
		}
		after, err := counts()
		if err != nil {
			return err
		}
		if fmt.Sprint(before) != fmt.Sprint(after) {
			return fmt.Errorf("v2 read added durable work: %v %v", before, after)
		}
		count, changed := 0, false
		verifier.afterVerify = func() error {
			count++
			if count == calls {
				changed = true
				_, err := s.store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID)
				return err
			}
			return nil
		}
		code, raw, err = nativeDependencyRPC(ctx, s, d.Token, nativeDependencyV2Query)
		verifier.afterVerify = nil
		if changed {
			if _, restoreErr := s.store.db.Exec("UPDATE runs SET generation=generation-1 WHERE id=?", ac.RunID); restoreErr != nil {
				return restoreErr
			}
		}
		if !changed || err != nil || code != 409 {
			return fmt.Errorf("v2 final owner changed: %d %s %v", code, raw, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		dead, undo, err := s.capability(canceled, "reconcile", ac)
		if err != nil {
			cancel()
			return err
		}
		cancel()
		defer undo()
		if code, raw, err = nativeDependencyRPC(ctx, s, dead.Token, nativeDependencyV2Query); err != nil || code != 401 {
			return fmt.Errorf("canceled v2 capability: %d %s %v", code, raw, err)
		}
		return nil
	})
	verifier = &nativeDependencyReadEngine{envelopeExecutionEngine: engine}
	e.Agents = verifier
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || len(engine.target.requests) != 1 {
		t.Fatal(run, err)
	}
}
