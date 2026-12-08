package workflows

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// This is a mechanism diagnostic, not attribution of the stopped I4 failure.
// SQL, Claim, Admit, installed verification and the capability are real. The
// action coordinate is test data; no helper/native/command is executed here.
func TestHelperIdentityBoundedReadReprovesLegitimateChildGrowth(t *testing.T) {
	e, store, root, _, child, snap := workflowPublicChildFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root.Status = RunStatusRunning
	if err := store.Claim(ctx, root, RunStatusQueued); err != nil {
		t.Fatal("original owner Claim", err)
	}
	ctx = fenceContext(ctx, root)
	service, err := e.newTaskStateService(ctx)
	if err != nil || service == nil {
		t.Fatal("real owned identity endpoint", err)
	}
	defer func() {
		if err := service.close(); err != nil {
			t.Error(err)
		}
	}()
	ac := ActionContext{RunID: root.ID, JobID: "call", StepID: "diagnostic-no-execution", AttemptID: "diagnostic-no-execution", Attempt: 1, Generation: root.Generation}
	d, revoke, err := service.capability(ctx, "validate_checkpoint", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	deadline, bounded := service.caps[d.Token].ctx.Deadline()
	wantDeadline, _ := ctx.Deadline()
	if !bounded || deadline != wantDeadline {
		t.Fatal("capability lost the original end", deadline, wantDeadline)
	}
	v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	joined := make(chan error, 1)
	var callsAtAdmission atomic.Int32
	go func() {
		select {
		case <-v.ready:
		case <-ctx.Done():
			v.joined <- ctx.Err()
			joined <- ctx.Err()
			return
		}
		err := store.Admit(ctx, child, snap)
		callsAtAdmission.Store(v.calls.Load())
		v.joined <- err
		joined <- err
	}()
	code, body := taskStateRPC(t, service, d.Token, `{"operation":"get_current_run"}`)
	if writer := <-joined; writer != nil {
		t.Fatal("actual captured child admission", writer)
	}
	if ctx.Err() != nil {
		t.Fatal("diagnostic exhausted the original end", ctx.Err())
	}
	var got HelperCurrentRun
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || got.RootRunID != root.ID || got.RuntimeOwner.RunID != root.ID || got.RuntimeOwner.Generation != root.Generation || got.OriginalAction.AttemptID != ac.AttemptID {
		t.Fatalf("same original bounded request must discard then fully reprove: HTTP=%d body=%s", code, body)
	}
	if v.calls.Load()-callsAtAdmission.Load() != 2 {
		t.Fatal("retry did not verify both physical rows", callsAtAdmission.Load(), v.calls.Load())
	}
	var generation int64
	var owner string
	if err := store.db.QueryRowContext(ctx, "SELECT generation,owner FROM runs WHERE id=?", root.ID).Scan(&generation, &owner); err != nil {
		t.Fatal(err)
	}
	if generation != root.Generation || owner != root.Owner {
		t.Fatal("child writer changed the active execution fence")
	}
	beforeFresh := v.calls.Load()
	code, body = taskStateRPC(t, service, d.Token, `{"operation":"get_current_run"}`)
	var fresh HelperCurrentRun
	if code != http.StatusOK || json.Unmarshal(body, &fresh) != nil || fresh.RootRunID != root.ID || fresh.RuntimeOwner.RunID != root.ID || fresh.RuntimeOwner.Generation != root.Generation || fresh.OriginalAction.AttemptID != ac.AttemptID {
		t.Fatalf("separate fresh full proof refused the legitimately enlarged family: HTTP=%d body=%s", code, body)
	}
	if v.calls.Load()-beforeFresh != 2 {
		t.Fatal("fresh proof did not verify both physical rows", beforeFresh, v.calls.Load())
	}
	t.Logf("same bounded request HTTP200 only after fresh proof of both physical rows; next request verifies both again; owner/generation/end unchanged")
}
