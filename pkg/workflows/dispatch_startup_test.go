package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDispatchStartupSharesOneFamilyButKeepsProjectionsFresh(t *testing.T) {
	_, store, root, ctx, _, _ := sourceClosureEndpoint(t, true)
	_, snap, err := store.Load(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	verifier := &helperIdentityCountingVerifier{NativePlanVerifier: store.nativePlanVerifier()}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = verifier
	store.nativePlanMu.Unlock()
	for call := 1; call <= 2; call++ {
		if err = store.CheckDispatcherAdmissionRecovery(ctx, snap.Package.Dispatch.WorkspaceDigest); err != nil {
			t.Fatal(err)
		}
		if verifier.calls != 2*call {
			t.Fatal("startup repeated family per member or reused previous observation", verifier.calls)
		}
	}
	if err = store.CheckDispatcherAdmissionRecovery(ctx, strings.Repeat("f", 64)); err == nil {
		t.Fatal("foreign workspace accepted")
	}
}

type startupMutationVerifier struct {
	NativePlanVerifier
	once   bool
	after  int
	calls  int
	change func() error
}

func (v *startupMutationVerifier) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, c, raw, r, s); err != nil {
		return err
	}
	v.calls++
	if !v.once && v.calls >= v.after {
		v.once = true
		return v.change()
	}
	return nil
}

func TestDispatchStartupRejectsChangesAndPartialFamilyObservations(t *testing.T) {
	for _, injury := range []string{"member-bytes", "new-member", "new-family", "delete-member", "owner", "root-input", "provenance", "refusal", "cancel"} {
		t.Run(injury, func(t *testing.T) {
			_, store, root, ctx, ac, _ := sourceClosureEndpoint(t, true)
			_, snap, err := store.Load(ctx, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			actual := store.nativePlanVerifier()
			v := &startupMutationVerifier{NativePlanVerifier: actual, change: func() error {
				var err error
				switch injury {
				case "member-bytes":
					_, err = store.db.Exec("UPDATE runs SET snapshot='{' WHERE id=?", ac.RunID)
				case "new-member", "new-family":
					origin := root.ID
					if injury == "new-family" {
						origin = "foreign"
					}
					_, err = store.db.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", randomID(), "succeeded", []byte(`{}`), []byte(`{"version":1}`), "", origin)
				case "delete-member":
					_, err = store.db.Exec("DELETE FROM runs WHERE id=?", ac.RunID)
				case "owner":
					_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
				case "root-input":
					_, err = store.db.Exec("UPDATE runs SET snapshot=json_set(CAST(snapshot AS TEXT),'$.inputs.injected','changed') WHERE id=?", root.ID)
				case "provenance":
					_, err = store.db.Exec("UPDATE runs SET snapshot=json_set(CAST(snapshot AS TEXT),'$.package.dispatch.workspace_digest',?) WHERE id=?", strings.Repeat("f", 64), root.ID)
				case "refusal":
					return errors.New("current policy deliberately refuses")
				case "cancel":
					cancel()
				}
				return err
			}}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			if err = store.CheckDispatcherAdmissionRecovery(ctx, snap.Package.Dispatch.WorkspaceDigest); err == nil {
				t.Fatal("startup accepted changed or partially checked state", injury)
			}
		})
	}
}

func TestDispatchStartupOrdinaryFamiliesAndProjectionTampering(t *testing.T) {
	for _, kind := range []string{"ordinary", "ordinary-dispatch", "removed-provenance", "bad-workspace", "bad-record", "bad-snapshot"} {
		t.Run(kind, func(t *testing.T) {
			e, store, _ := containerExecutor(t)
			t.Cleanup(func() {
				_ = filepath.WalkDir(filepath.Join(store.Dir, "assets"), func(name string, entry fs.DirEntry, err error) error {
					if err == nil && entry.IsDir() {
						return os.Chmod(name, 0700)
					}
					return err
				})
			})
			source := packageSourceFixture([]AssetInput{{Path: "workflows/main.yml", Mode: 0644, Data: []byte("jobs: {work: {steps: [{argv: [forbidden-no-execution]}]}}\n")}})
			provenance := DispatchProvenance{Version: 1, RequestID: "ordinary-startup", Purpose: "workflow", RequestDigest: strings.Repeat("1", 64), WorkspaceDigest: strings.Repeat("2", 64), SourceDigest: strings.Repeat("3", 64), HostDigest: strings.Repeat("4", 64), Skill: "task"}
			if kind != "ordinary" {
				source.Binding.Dispatch = &provenance
			}
			run, err := e.Prepare(t.Context(), RunRequest{Ref: "workflows/main.yml", Package: source, RequestID: provenance.RequestID})
			if err != nil {
				t.Fatal(err)
			}
			_, snap, err := store.Load(t.Context(), run.ID)
			if err != nil || snap.NativePlan != nil {
				t.Fatal("ordinary fixture became native", err)
			}
			digest := provenance.WorkspaceDigest
			if kind == "ordinary" {
				digest = ""
			}
			switch kind {
			case "removed-provenance":
				_, err = store.db.Exec("UPDATE runs SET snapshot=json_remove(CAST(snapshot AS TEXT),'$.package.dispatch') WHERE id=?", run.ID)
			case "bad-workspace":
				digest = strings.Repeat("f", 64)
			case "bad-record":
				_, err = store.db.Exec("UPDATE runs SET record='{' WHERE id=?", run.ID)
			case "bad-snapshot":
				_, err = store.db.Exec("UPDATE runs SET snapshot='{' WHERE id=?", run.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			err = store.CheckDispatcherAdmissionRecovery(t.Context(), digest)
			if (err == nil) != (kind == "ordinary" || kind == "ordinary-dispatch") {
				t.Fatal(kind, err)
			}
		})
	}
}

func TestDispatchStartupObservationBoundsAndDetachedProjection(t *testing.T) {
	run := Run{ID: "member", OriginID: "root"}
	snap := Snapshot{Package: &PackageBinding{Name: "original"}, Hashes: map[string]string{"original": "value"}}
	record, err := marshalRunRecord(&run)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	row := dispatchStartupRow{record: sha256.Sum256(record), snapshot: sha256.Sum256(raw), origin: "root"}
	for _, kind := range []string{"detached", "bytes", "members"} {
		t.Run(kind, func(t *testing.T) {
			view := &dispatchStartupFamily{rows: map[string]dispatchStartupRow{run.ID: row}, members: map[string]dispatchStartupMember{}}
			if kind == "bytes" {
				view.retainedBytes = maxNativePlanFamilyCheckpointBytes
			}
			if kind == "members" {
				for i := range MaxHelperFiles {
					view.members[fmt.Sprint(i)] = dispatchStartupMember{}
				}
			}
			got, err := view.detached(run, snap)
			if kind != "detached" {
				if err == nil {
					t.Fatal("observation bound accepted", kind)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got.snapshot.Package.Name = "callback change"
			got.snapshot.Hashes["original"] = "changed"
			if snap.Package.Name != "original" || snap.Hashes["original"] != "value" {
				t.Fatal("projection borrowed mutable callback graph")
			}
		})
	}
}

func TestDispatchStartupFreshObservationRejectsSourceAndPolicyDrift(t *testing.T) {
	for _, kind := range []string{"source", "policy"} {
		t.Run(kind, func(t *testing.T) {
			_, store, root, ctx, _, _ := sourceClosureEndpoint(t, true)
			_, snap, err := store.Load(ctx, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			digest := snap.Package.Dispatch.WorkspaceDigest
			if err = store.CheckDispatcherAdmissionRecovery(ctx, digest); err != nil {
				t.Fatal(err)
			}
			if kind == "source" {
				dir, err := store.AssetBundlePath(snap.NativePlan.Source)
				if err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(dir, "workflows/main.yml")
				if err = os.Chmod(name, 0600); err == nil {
					err = os.WriteFile(name, []byte("changed source"), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
			} else {
				store.nativePlanMu.Lock()
				store.nativePlanEngine = NativePlanVerifierFunc(func(context.Context, *NativePlanCapture, json.RawMessage, Run, Snapshot) error {
					return errors.New("new installed policy refuses")
				})
				store.nativePlanMu.Unlock()
			}
			if err = store.CheckDispatcherAdmissionRecovery(ctx, digest); err == nil {
				t.Fatal("prior observation authorized changed source or policy")
			}
		})
	}
}

func TestDispatchStartupFinalFenceRejectsConcurrentPublication(t *testing.T) {
	for _, kind := range []string{"row", "membership"} {
		t.Run(kind, func(t *testing.T) {
			_, store, root, ctx, _, _ := sourceClosureEndpoint(t, true)
			_, snap, err := store.Load(ctx, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			v := &startupMutationVerifier{NativePlanVerifier: store.nativePlanVerifier(), after: 2, change: func() error {
				// Publish after the last family member has passed its actual verifier.
				// The observation must still reject this independent concurrent writer.
				done := make(chan error, 1)
				go func() {
					var err error
					if kind == "row" {
						_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
					} else {
						id := randomID()
						record, encodeErr := marshalRunRecord(&Run{Version: 1, ID: id, Status: RunStatusSucceeded})
						if encodeErr != nil {
							done <- encodeErr
							return
						}
						_, err = store.db.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id) VALUES(?,?,?,?,?,?)", id, "succeeded", record, []byte(`{"version":1}`), "", "")
					}
					done <- err
				}()
				return <-done
			}}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			err = store.CheckDispatcherAdmissionRecovery(ctx, snap.Package.Dispatch.WorkspaceDigest)
			if err == nil || v.calls != 2 || !strings.Contains(err.Error(), "dispatcher recovery") {
				t.Fatal("final exact-row/membership fence did not reject publication", v.calls, err)
			}
		})
	}
}
