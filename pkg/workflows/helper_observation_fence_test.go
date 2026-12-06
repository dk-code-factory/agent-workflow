package workflows

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// Pause only after the last physical member has passed the actual installed
// verifier. A separate SQL writer then changes the observation before return.
type helperObservationBarrier struct {
	NativePlanVerifier
	calls  int
	ready  chan struct{}
	joined chan error
}

func (v *helperObservationBarrier) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	v.calls++
	if v.calls == 2 {
		close(v.ready)
		select {
		case err := <-v.joined:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestHelperObservationRejectsConcurrentRowAndAdmissionChanges(t *testing.T) {
	for _, injury := range []string{"root-snapshot", "original-snapshot", "root-record", "generation", "owner", "origin", "member-added", "member-removed", "admission-removed", "admission-foreign", "cancel", "finalizing"} {
		t.Run(injury, func(t *testing.T) {
			_, store, root, ctx, ac, _ := sourceClosureEndpoint(t, true)
			foreign, _ := taskStateRun(t, store, "")
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			v := &helperObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					return
				}
				var err error
				switch injury {
				case "root-snapshot":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=snapshot || ' ' WHERE id=?", root.ID)
				case "original-snapshot":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=snapshot || ' ' WHERE id=?", ac.RunID)
				case "root-record":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET record=record || ' ' WHERE id=?", root.ID)
				case "generation":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
				case "owner":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET owner='foreign' WHERE id=?", ac.RunID)
				case "origin":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET origin_id=? WHERE id=?", foreign.ID, root.ID)
				case "member-added":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET origin_id=? WHERE id=?", root.ID, foreign.ID)
				case "member-removed":
					_, err = store.db.ExecContext(ctx, "UPDATE runs SET origin_id=? WHERE id=?", foreign.ID, ac.RunID)
				case "admission-removed":
					_, err = store.db.ExecContext(ctx, "DELETE FROM admission_requests WHERE request_id='native-dependency-request'")
				case "admission-foreign":
					_, err = store.db.ExecContext(ctx, "UPDATE admission_requests SET run_id=? WHERE request_id='native-dependency-request'", foreign.ID)
				case "cancel":
					_, err = store.db.ExecContext(ctx, "INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", root.ID)
				case "finalizing":
					_, err = store.db.ExecContext(ctx, "UPDATE executions SET finalizing=1 WHERE run_id=?", root.ID)
				}
				v.joined <- err
			}()
			got, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"})
			cancel()
			<-writerDone
			if got != nil || err == nil || v.calls != 2 {
				t.Fatalf("changed observation escaped: result=%+v error=%v callbacks=%d", got, err, v.calls)
			}
		})
	}
}

func TestHelperObservationPrivateWitnessBounds(t *testing.T) {
	for _, injury := range []string{"byte-overflow", "member-overflow", "duplicate", "foreign-origin"} {
		t.Run(injury, func(t *testing.T) {
			v := &helperIdentityFamilyRead{origin: "root"}
			switch injury {
			case "byte-overflow":
				v.bytes = maxNativePlanFamilyCheckpointBytes - 1
			case "member-overflow":
				v.rows = make(map[string]nativePlanFamilyCheckpoint, MaxHelperFiles)
				for i := 0; i < MaxHelperFiles; i++ {
					v.rows[string(rune(i))] = nativePlanFamilyCheckpoint{}
				}
			case "duplicate":
				if err := v.retain("member", []byte("r"), []byte("s"), 1, "owner", "root"); err != nil {
					t.Fatal(err)
				}
			case "foreign-origin":
				v.origin = "foreign"
			}
			if err := v.retain("member", []byte("r"), []byte("s"), 1, "owner", "root"); err == nil {
				t.Fatal("partial or foreign private witness accepted")
			}
		})
	}
}

type helperSourceFinalReadVerifier struct {
	NativePlanVerifier
	calls  int
	cancel context.CancelFunc
}

func (v *helperSourceFinalReadVerifier) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	v.calls++
	if v.calls == 3 {
		if v.cancel != nil {
			v.cancel()
			return ctx.Err()
		}
		return nativePlanInvalid()
	}
	return v.NativePlanVerifier.VerifyNativePlan(ctx, capture, raw, run, snap)
}

func TestHelperSourceObservationRetainsFreshFinalVerification(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "later-current-policy-refusal", true: "canceled-at-final-read"}[canceled], func(t *testing.T) {
			s, store, _, ctx, ac, _ := sourceClosureEndpoint(t, true)
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			v := &helperSourceFinalReadVerifier{NativePlanVerifier: store.currentNativePlanVerifier()}
			if canceled {
				v.cancel = cancel
			}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			got, err := s.readHelperSourceClosure(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"})
			if got != nil || err == nil || v.calls != 3 {
				t.Fatalf("earlier proof replaced final verification: result=%+v err=%v callbacks=%d", got, err, v.calls)
			}
		})
	}
}
