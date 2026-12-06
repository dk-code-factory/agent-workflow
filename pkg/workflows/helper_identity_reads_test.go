package workflows

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type helperIdentityCountingVerifier struct {
	NativePlanVerifier
	calls int
}

func TestHelperCurrentRunDistinctRowsStayFreshAndRejectForeignRoots(t *testing.T) {
	for _, injury := range []string{"stale", "cancel", "finalizing", "admission", "source", "foreign-original"} {
		t.Run(injury, func(t *testing.T) {
			_, store, run, ctx, ac, _ := sourceClosureEndpoint(t, true)
			invocation := &helperInvocation{helperCoordinate(ac), "reconcile"}
			if _, err := store.currentHelperRun(ctx, invocation); err != nil {
				t.Fatal(err)
			}
			var err error
			switch injury {
			case "stale":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID)
			case "cancel":
				_, err = store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", run.ID)
			case "finalizing":
				_, err = store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", run.ID)
			case "admission":
				_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "native-dependency-request")
			case "source":
				_, snap, loadErr := store.Load(t.Context(), run.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				root, pathErr := store.AssetBundlePath(snap.NativePlan.Source)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				name := filepath.Join(root, "workflows/main.yml")
				if err = os.Chmod(name, 0600); err == nil {
					err = os.WriteFile(name, []byte("changed source"), 0600)
				}
			case "foreign-original":
				foreign, _ := taskStateRun(t, store, "")
				invocation.action.RunID = foreign.ID
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := store.currentHelperRun(ctx, invocation); err == nil || got != nil {
				t.Fatal("earlier identity read authorized changed/foreign root", got, err)
			}
		})
	}
}

func (v *helperIdentityCountingVerifier) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	v.calls++
	return v.NativePlanVerifier.VerifyNativePlan(ctx, capture, raw, run, snap)
}

func TestHelperCurrentRunLoadsEachDistinctPhysicalRowOnce(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(map[bool]string{false: "same-root", true: "original-child-active-root"}[nested], func(t *testing.T) {
			_, store, run, ctx, ac, _ := sourceClosureEndpoint(t, nested)
			verifier := &helperIdentityCountingVerifier{NativePlanVerifier: store.currentNativePlanVerifier()}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = verifier
			store.nativePlanMu.Unlock()
			got, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"})
			want := 2 // One row Load plus the independent dispatch projection check.
			if nested {
				want = 6 // Two row Loads plus dispatch projection; each verifies both members.
			}
			if err != nil || got.RootRunID != run.ID || got.OriginalAction.RunID != ac.RunID || got.RuntimeOwner.Generation <= got.OriginalAction.Generation || verifier.calls != want {
				t.Fatalf("fresh family verification count=%d want=%d result=%+v error=%v", verifier.calls, want, got, err)
			}
			// A later independent read verifies the complete family again.
			if _, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"}); err != nil || verifier.calls != 2*want {
				t.Fatal("verification escaped its individual read", verifier.calls, err)
			}
		})
	}
}
