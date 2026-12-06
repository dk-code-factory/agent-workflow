package workflows

import (
	"context"
	"encoding/json"
	"testing"
)

type helperMetadataCountingEngine struct {
	*boundExecutionEngine
	count int
}

func (p *helperMetadataCountingEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
	p.count++
	return p.boundExecutionEngine.VerifyNativePlan(ctx, c, raw, r, s)
}
func TestHelperCheckpointMetadataVerifiesEachFamilyOnce(t *testing.T) {
	e, _, engine, boundary, req := boundExecutionFixture(t)
	probe := &helperMetadataCountingEngine{boundExecutionEngine: engine}
	e.Agents = probe
	root, err := e.Run(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx := fenceContext(t.Context(), root)
	probe.count = 0
	service, err := e.newTaskStateService(ctx)
	if err != nil || service != nil {
		t.Fatal(service, err)
	}
	t.Logf("newTaskStateService empty group actual family verifier callbacks=%d", probe.count)
	if probe.count != 2 {
		t.Fatal("expected one fresh family pass", probe.count)
	}
	probe.count = 0
	if err = e.validateContainerRecoveryRequest(ctx, ActionContext{}, json.RawMessage(`{}`), json.RawMessage(`{}`), ActionValue{}); err != nil {
		t.Fatal(err)
	}
	t.Logf("validateContainerRecoveryRequest empty group actual family verifier callbacks=%d", probe.count)
	if probe.count != 2 || boundary.calls != 1 {
		t.Fatal(probe.count, boundary.calls)
	}
	// The scalar cache is now warm; a new hook still checks current policy.
	probe.denied = true
	probe.count = 0
	if service, err = e.newTaskStateService(ctx); err == nil || service != nil || probe.count == 0 {
		t.Fatal("cached metadata skipped fresh policy verification", service, err, probe.count)
	}
}

func TestHelperCheckpointMetadataRetainsIdentityOnlyScopeAndRejectsChangedBinding(t *testing.T) {
	_, store, run, ctx, _ := currentRunFixture(t)
	for pass := 0; pass < 2; pass++ {
		metadata, err := store.checkpointHelperMetadata(ctx, run.ID)
		if err != nil || metadata.group != "" || !metadata.identityOnly {
			t.Fatal("native dispatcher identity scope changed", metadata, err)
		}
	}
	var raw []byte
	if err := store.db.QueryRow("SELECT snapshot FROM runs WHERE id=?", run.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	snap.Package.Dispatch = nil
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID); err != nil {
		t.Fatal(err)
	}
	metadata, err := store.checkpointHelperMetadata(ctx, run.ID)
	if err == nil || metadata.group != "" || metadata.identityOnly {
		t.Fatal("changed native dispatcher binding reused identity scope", metadata, err)
	}
}

func TestHelperCheckpointMetadataOrdinaryGroupsStayOutsideIdentityOnlyScope(t *testing.T) {
	store := taskStateStore(t)
	run, ctx := taskStateRun(t, store, "ordinary-group")
	metadata, err := store.checkpointHelperMetadata(ctx, run.ID)
	if err != nil || metadata.group != "ordinary-group" || metadata.identityOnly {
		t.Fatal(metadata, err)
	}
}
