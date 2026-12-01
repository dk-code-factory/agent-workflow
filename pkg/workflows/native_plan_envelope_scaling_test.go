package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func nativeEnvelopeOrderedFixture(t *testing.T, count, padding int) (*Executor, *SQLiteStore, *envelopeExecutionEngine, *Run, Snapshot) {
	t.Helper()
	items := make([]map[string]any, count)
	for i := range items {
		items[i] = map[string]any{"id": fmt.Sprintf("item-%d", i)}
	}
	raw, _ := json.Marshal(items)
	root := "jobs:\n  call:\n    uses: workflows/child.yml\n    for-each: {items: " + string(raw) + ", key: '${{ item.id }}'}\n    with: {payload: '${{ item }}'}\n"
	child := "on: {workflow_call: {inputs: {payload: {type: object, required: true}}}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n"
	e, store, engine, boundary, req := envelopeBoundFixture(t, root, child)
	if padding != 0 {
		recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
			record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "large-captured-resource.txt", Mode: 0644, Data: []byte(strings.Repeat("x", padding))}})
		})
	}
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != count {
		t.Fatal(run, err, boundary.calls)
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return e, store, engine, run, snap
}

func TestNativeEnvelopeFreshLoadsVerifyEveryWitnessAndOwnedLink(t *testing.T) {
	for _, corrupt := range []string{"source-bytes", "source-owner", "record-bytes", "child-source-link", "child-record-link", "child-witness-link", "child-witness-bytes", "child-engine-controls"} {
		t.Run(corrupt, func(t *testing.T) {
			_, store, engine, root, snap := nativeEnvelopeOrderedFixture(t, 2, 1024)
			childID := iterationChildID(root.ID, "call", "item-1", 1)
			_, childSnap, _, err := store.loadNativePlanCheckpoint(t.Context(), childID)
			if err != nil {
				t.Fatal(err)
			}
			var checked []string
			engineDenied := false
			verifier := NativePlanVerifierFunc(func(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
				checked = append(checked, r.ID)
				if engineDenied && r.ID == childID {
					return nativePlanInvalid()
				}
				return engine.VerifyNativePlan(ctx, c, raw, r, s)
			})
			if err := store.verifyNativePlan(t.Context(), childID, verifier); err != nil || len(checked) != 3 {
				t.Fatal("every physical member needs actual engine comparison", checked, err)
			}
			switch corrupt {
			case "child-source-link", "child-record-link", "child-witness-link":
				bundle := childSnap.NativePlan.Source
				if corrupt == "child-record-link" {
					bundle = childSnap.NativePlan.Record
				} else if corrupt == "child-witness-link" {
					bundle = childSnap.NativePlan.Occurrence
				}
				if _, err := store.db.ExecContext(t.Context(), "DELETE FROM run_helper_assets WHERE run_id=? AND asset_id=?", childID, bundle.ID); err != nil {
					t.Fatal(err)
				}
			case "child-engine-controls":
				engineDenied = true
			default:
				bundle := snap.NativePlan.Source
				name := "files/large-captured-resource.txt"
				if corrupt == "source-owner" {
					name = "owner.json"
				} else if corrupt == "record-bytes" {
					bundle, name = snap.NativePlan.Record, "files/native-plan.json"
				} else if corrupt == "child-witness-bytes" {
					bundle, name = childSnap.NativePlan.Occurrence, "files/native-occurrence.json"
				}
				directory, err := store.assetBundleDirectory(bundle)
				if err != nil {
					t.Fatal(err)
				}
				name = filepath.Join(directory, filepath.FromSlash(name))
				info, err := os.Stat(name)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				raw[0] ^= 1
				if err = os.Chmod(name, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(name, raw, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.Chmod(name, info.Mode().Perm()); err != nil {
					t.Fatal(err)
				}
			}
			var verificationErr error
			if corrupt == "child-engine-controls" {
				verificationErr = store.verifyNativePlan(t.Context(), root.ID, verifier)
			} else {
				_, _, verificationErr = store.Load(t.Context(), root.ID)
			}
			if verificationErr == nil {
				t.Fatal("later verification trusted earlier family verification", corrupt)
			}
		})
	}
}

func TestNativeEnvelopeFamilyVerificationRemainsCancellable(t *testing.T) {
	_, store, engine, root, _ := nativeEnvelopeOrderedFixture(t, 2, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checks := 0
	verifier := NativePlanVerifierFunc(func(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
		err := engine.VerifyNativePlan(ctx, c, raw, r, s)
		checks++
		cancel()
		return err
	})
	if err := store.verifyNativePlan(ctx, root.ID, verifier); err == nil || checks != 1 {
		t.Fatal("family comparison ignored cancellation", checks, err)
	}
}

func TestNativeEnvelopeOrderedLookupScopesHistoryAndUsesPrimaryKey(t *testing.T) {
	_, store, _, root, _ := nativeEnvelopeOrderedFixture(t, 2, 0)
	// Both unrelated families and unrelated jobs can have arbitrarily large or
	// corrupt history. Put that history first so an unscoped JSON scan fails.
	if _, err := store.db.ExecContext(t.Context(), "INSERT INTO runs(id,status,record,snapshot,updated,origin_id,generation,owner,admitted) SELECT 'unrelated',status,record,snapshot,updated,'unrelated',generation,owner,admitted FROM runs WHERE id=?", root.ID); err != nil {
		t.Fatal(err)
	}
	for i, scope := range [][2]string{{"unrelated", "call"}, {root.ID, "unrelated-job"}} {
		if _, err := store.db.ExecContext(t.Context(), "INSERT INTO iteration_plans VALUES(?,?,?)", scope[0], scope[1], []byte(`not-json`)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<2048) INSERT INTO iteration_attempts(rowid,run_id,job_id,item_key,number,phase,record) SELECT -(?+x),?,?,CAST(x AS TEXT),1,'admitted',CAST('not-json' AS BLOB) FROM n`, i*2048, scope[0], scope[1]); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := store.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+nativePlanOrderedAdmissionsQuery, root.ID, "call")
	if err != nil {
		t.Fatal(err)
	}
	var detail string
	for rows.Next() {
		var id, parent, unused int
		var text string
		if err := rows.Scan(&id, &parent, &unused, &text); err != nil {
			t.Fatal(err)
		}
		detail += text
	}
	err = rows.Err()
	rows.Close()
	if err != nil || !strings.Contains(detail, "SEARCH") || !strings.Contains(detail, "run_id=? AND job_id=?") || strings.Contains(detail, "SCAN") {
		t.Fatal("ordered verification must use the pertinent journal primary-key prefix", detail, err)
	}
	t.Logf("4096 unrelated admission rows excluded by query plan: %s", detail)
	if _, _, err := store.Load(t.Context(), root.ID); err != nil {
		t.Fatal("unrelated retained history affected current family", err)
	}
	// The pertinent committed admission remains mandatory on every later Load.
	if _, err := store.db.ExecContext(t.Context(), "DELETE FROM iteration_attempts WHERE run_id=? AND job_id='call' AND item_key='item-1' AND phase='admitted'", root.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(t.Context(), root.ID); err == nil {
		t.Fatal("missing pertinent admission accepted")
	}
}

func TestNativeEnvelopeOrderedLookupRetainsExactAdmissionChecks(t *testing.T) {
	_, store, _, root, _ := nativeEnvelopeOrderedFixture(t, 2, 0)
	var original []byte
	if err := store.db.QueryRowContext(t.Context(), "SELECT record FROM iteration_attempts WHERE run_id=? AND job_id='call' AND item_key='item-1' AND phase='admitted'", root.ID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"fingerprint", "key", "attempt", "child", "plan-fingerprint", "number"} {
		t.Run(change, func(t *testing.T) {
			var item IterationItemResult
			if err := decodeJSONWithNumbers(original, &item); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "key":
				item.Key = "foreign-item"
			case "attempt":
				item.Attempt++
			case "child":
				item.ChildID = iterationChildID("foreign-parent", "call", item.Key, item.Attempt)
			case "plan-fingerprint":
				item.PlanFingerprint = "foreign-plan"
			case "number":
				item.Number = 1
			}
			item.Fingerprint = iterationResultHash(item)
			if change == "fingerprint" {
				item.Fingerprint = "foreign-fingerprint"
			}
			raw, _ := json.Marshal(item)
			if _, err := store.db.ExecContext(t.Context(), "UPDATE iteration_attempts SET record=? WHERE run_id=? AND job_id='call' AND item_key='item-1' AND phase='admitted'", raw, root.ID); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.Load(t.Context(), root.ID); err == nil {
				t.Fatal("changed pertinent admission accepted", change)
			}
			if _, err := store.db.ExecContext(t.Context(), "UPDATE iteration_attempts SET record=? WHERE run_id=? AND job_id='call' AND item_key='item-1' AND phase='admitted'", original, root.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
	plan, err := store.IterationPlan(t.Context(), root.ID, "call")
	if err != nil {
		t.Fatal(err)
	}
	plan.Items[1].Inputs = map[string]any{"payload": map[string]any{"id": "foreign-input"}}
	raw, _ := json.Marshal(plan)
	if _, err := store.db.ExecContext(t.Context(), "UPDATE iteration_plans SET record=? WHERE run_id=? AND job_id='call'", raw, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(t.Context(), root.ID); err == nil {
		t.Fatal("changed immutable plan input accepted")
	}
}
