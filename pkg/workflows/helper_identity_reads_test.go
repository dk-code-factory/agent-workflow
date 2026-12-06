package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestHelperCurrentRunSharesOneFamilyPassAndKeepsAdmissionIndependent(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(map[bool]string{false: "same-root", true: "original-child-active-root"}[nested], func(t *testing.T) {
			_, store, run, ctx, ac, _ := sourceClosureEndpoint(t, nested)
			verifier := &helperIdentityCountingVerifier{NativePlanVerifier: store.currentNativePlanVerifier()}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = verifier
			store.nativePlanMu.Unlock()
			started := time.Now()
			got, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"})
			want := 1 // One fresh full family pass; admission is independently joined under the final SQL fence.
			if nested {
				want = 2 // Both physical rows, once each; a later RPC starts another full pass.
			}
			if err != nil || got.RootRunID != run.ID || got.OriginalAction.RunID != ac.RunID || got.RuntimeOwner.Generation <= got.OriginalAction.Generation || verifier.calls != want {
				t.Fatalf("fresh family verification count=%d want=%d result=%+v error=%v", verifier.calls, want, got, err)
			}
			t.Logf("current identity fresh-family callbacks=%d elapsed=%s", verifier.calls, time.Since(started))
			// A later independent read verifies the complete family again.
			if _, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"}); err != nil || verifier.calls != 2*want {
				t.Fatal("verification escaped its individual read", verifier.calls, err)
			}
		})
	}
}

// An arbitrary installed verifier can retain its callback's snapshot. Identity
// observations must not borrow mutable package, hash or native-plan pointers.
func TestHelperIdentityFamilyObservationIsDetached(t *testing.T) {
	_, store, root, ctx, ac, _ := sourceClosureEndpoint(t, true)
	_, snap, err := store.Load(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	view := &helperIdentityFamilyRead{origin: root.ID, wanted: map[string]bool{root.ID: true, ac.RunID: true}, members: map[string]*helperIdentityCheckpoint{}}
	if err := view.observe(*root, snap); err != nil {
		t.Fatal(err)
	}
	got := view.members[root.ID]
	if got.run.ID != root.ID || got.snapshot.Package == snap.Package || got.snapshot.Package.Dispatch == snap.Package.Dispatch || got.snapshot.Package.Assets == snap.Package.Assets || got.snapshot.NativePlan == snap.NativePlan {
		t.Fatal("identity retained an arbitrary verifier's mutable snapshot")
	}
	packageName, requestID, planSHA := got.snapshot.Package.Name, got.snapshot.RequestID, got.snapshot.NativePlan.SHA256
	snap.Package.Name = "foreign"
	snap.Package.Dispatch.RequestID = "foreign"
	snap.Package.Assets.Entries[0].Path = "foreign"
	snap.Hashes["foreign"] = "foreign"
	snap.NativePlan.SHA256 = "foreign"
	if got.snapshot.Package.Name != packageName || got.snapshot.RequestID != requestID || got.snapshot.NativePlan.SHA256 != planSHA || got.snapshot.Package.Dispatch.RequestID == "foreign" || got.snapshot.Package.Assets.Entries[0].Path == "foreign" || got.snapshot.Hashes["foreign"] != "" {
		t.Fatal("verifier mutation changed the detached identity")
	}
}

type helperIdentityRejectingVerifier struct {
	NativePlanVerifier
	calls  int
	cancel context.CancelFunc
}

func (v *helperIdentityRejectingVerifier) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	v.calls++
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, capture, raw, run, snap); err != nil {
		return err
	}
	if v.calls == 2 {
		if v.cancel != nil {
			v.cancel()
			return nil
		}
		return errors.New("reject later physical member")
	}
	return nil
}

func TestHelperIdentityFamilyDoesNotPublishPartialVerification(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "later-member-refusal", true: "canceled-after-verification"}[canceled], func(t *testing.T) {
			_, store, root, ctx, ac, _ := sourceClosureEndpoint(t, true)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			v := &helperIdentityRejectingVerifier{NativePlanVerifier: store.nativePlanVerifier()}
			if canceled {
				v.cancel = cancel
			}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			got, err := store.loadHelperIdentityFamily(ctx, ac.RunID, root.ID)
			if err == nil || got != nil || v.calls != 2 {
				t.Fatal("partial/canceled family escaped", got, err, v.calls)
			}
		})
	}
}

func TestHelperIdentityFamilySharesOnlyExactPhysicalRows(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(map[bool]string{false: "same-root", true: "original-child-active-root"}[nested], func(t *testing.T) {
			_, store, root, ctx, ac, _ := sourceClosureEndpoint(t, nested)
			got, err := store.loadHelperIdentityFamily(ctx, ac.RunID, root.ID)
			want := 1
			if nested {
				want = 2
			}
			if err != nil || len(got) != want {
				t.Fatal("exact original/active/root observations differ", len(got), err)
			}
			if (got[ac.RunID] == got[root.ID]) == nested {
				t.Fatal("observations alias different physical rows or duplicate the same root")
			}
			for id, member := range got {
				if id != member.run.ID || member.run.OriginID != root.ID || member.snapshot.Definitions != nil || member.snapshot.Inputs != nil {
					t.Fatal("observation escaped its exact physical identity", id)
				}
			}
			if ac.RunID != root.ID && got[ac.RunID].snapshot.Package != nil {
				t.Fatal("child observation copied unnecessary root package")
			}
		})
	}
}
