package workflows

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

type helperSelectedComponentTestEngine struct{ *helperComponentTestEngine }

func (e *helperSelectedComponentTestEngine) InspectNativePlanSelectedComponentControls(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, s HelperComponentSelection) (*NativeComponentControls, error) {
	return e.InspectNativePlanComponentControls(ctx, c, raw, s)
}

func TestHelperSelectedComponentAuthenticatedPhasesAndClosedQuery(t *testing.T) {
	s, store, run, ctx, ac, engine := helperComponentEndpoint(t)
	s.executor.Agents = &helperSelectedComponentTestEngine{engine}
	query := strings.Replace(helperComponentQuery, "inspect_component_controls_v1", "inspect_selected_component_controls_v1", 1)
	var before int
	if err := store.db.QueryRow("SELECT count(*) FROM events").Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
		d, revoke, err := s.capability(ctx, phase, ac)
		if err != nil {
			t.Fatal(err)
		}
		code, raw := taskStateRPC(t, s, d.Token, query)
		var got HelperComponentEvidence
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Kind != "helper-selected-component-controls-v1" || got.CurrentRun.RootRunID != run.ID || got.CurrentRun.Phase != phase || got.ExecutionAuthority != "none" || got.TaskPayload != "not_validated" || len(got.InputsDigest) != 64 {
			t.Fatalf("selected read: %d %s", code, raw)
		}
		for _, key := range []string{"source", "skills", "identity", "root", "path"} {
			altered := strings.Replace(query, `"component":{`, `"component":{"`+key+`":"foreign",`, 1)
			if code, _ := taskStateRPC(t, s, d.Token, altered); code != http.StatusBadRequest {
				t.Fatal("selected query accepted authority", key, code)
			}
		}
		revoke()
		if code, _ := taskStateRPC(t, s, d.Token, query); code != http.StatusUnauthorized {
			t.Fatal("revoked selected capability accepted", code)
		}
	}
	var after, groups int
	_ = store.db.QueryRow("SELECT count(*) FROM events").Scan(&after)
	_ = store.db.QueryRow("SELECT count(*) FROM task_groups").Scan(&groups)
	if before != after || groups != 0 || engine.calls != 4 {
		t.Fatal("selected read changed durable authority", before, after, groups, engine.calls)
	}
}
