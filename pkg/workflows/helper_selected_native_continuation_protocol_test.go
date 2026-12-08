package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSelectedNativeContinuationClosedPhasesNoEffects(t *testing.T) {
	for _, raw := range []string{`{}`, `{"operation":"get_current_selected_native_continuation_v1","agent":"agent_a"}`, `{"operation":"get_current_selected_native_continuation_v1","round":1}`, `{"operation":"get_current_selected_native_continuation_v1"} {}`, `{"operation":true}`, `{"operation":"get_current_native_dependency_v2"}`, `{"Operation":"get_current_selected_native_continuation_v1"}`, `{"operation":"get_current_selected_native_continuation_v1","operation":"get_current_selected_native_continuation_v1"}`} {
		if decodeHelperSelectedNativeContinuation([]byte(raw)) == nil {
			t.Fatalf("accepted selector/invalid frame %s", raw)
		}
	}
	if err := decodeHelperSelectedNativeContinuation([]byte(selectedContinuationQuery)); err != nil {
		t.Fatal(err)
	}
	checked := false
	e, _, _, req := selectedContinuationFixture(t, "codex-app-server@0.173.0/local-skill-no-delegation-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		counts := func() ([]int, error) {
			values := []int{}
			for _, table := range []string{"events", "runs", "attempts", "action_attempts", "workers", "messages", "usage_invocations", "usage_observations", "task_state_requests"} {
				var n int
				if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
					return nil, err
				}
				values = append(values, n)
			}
			return values, nil
		}
		before, err := counts()
		if err != nil {
			return err
		}
		for _, phase := range []string{"execute", "validate_checkpoint", "reconcile"} {
			cap, revoke, err := s.capability(ctx, phase, ac)
			if err != nil {
				return err
			}
			code, raw, err := nativeDependencyRPC(ctx, s, cap.Token, selectedContinuationQuery)
			if err != nil || code != 200 {
				revoke()
				return fmt.Errorf("%s: %d %s %v", phase, code, raw, err)
			}
			var out map[string]any
			if json.Unmarshal(raw, &out) != nil || out["execution_authority"] != "none" || strings.Contains(string(raw), "opaque-claim") || strings.Contains(string(raw), "Check the previous report") || strings.Contains(string(raw), "selected-original-session") {
				revoke()
				return fmt.Errorf("private data or authority leaked")
			}
			revoke()
			code, _, err = nativeDependencyRPC(ctx, s, cap.Token, selectedContinuationQuery)
			if err != nil || code != 401 {
				return fmt.Errorf("revoked capability: %d %v", code, err)
			}
		}
		cap, revoke, err := s.capability(ctx, "bindings", ac)
		if err != nil {
			return err
		}
		defer revoke()
		code, _, err := nativeDependencyRPC(ctx, s, cap.Token, selectedContinuationQuery)
		if err != nil || code != 409 {
			return fmt.Errorf("preadmission binding borrowed physical attempt: %d %v", code, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		dead, undo, err := s.capability(canceled, "execute", ac)
		if err != nil {
			cancel()
			return err
		}
		defer undo()
		cancel()
		code, _, err = nativeDependencyRPC(ctx, s, dead.Token, selectedContinuationQuery)
		if err != nil || code != 401 {
			return fmt.Errorf("canceled capability: %d %v", code, err)
		}
		expired, expire := context.WithDeadline(ctx, time.Now().Add(-time.Nanosecond))
		defer expire()
		if out, err := s.readHelperSelectedNativeContinuation(expired, &helperInvocation{helperCoordinate(ac), "execute"}); out != nil || err == nil {
			return fmt.Errorf("expired original context returned continuation")
		}
		after, err := counts()
		if err != nil {
			return err
		}
		if fmt.Sprint(before) != fmt.Sprint(after) {
			return fmt.Errorf("readonly continuation added durable work: %v %v", before, after)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal("closed actual helper", err, checked)
	}
}
