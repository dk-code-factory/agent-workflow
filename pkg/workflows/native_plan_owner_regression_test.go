package workflows

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestNativePlanOwnerRecordPersistsAcrossTransitions(t *testing.T) {
	for _, transition := range []string{"admit", "claim", "save", "queue-resume", "interrupt", "recover", "restore-quarantine"} {
		t.Run(transition, func(t *testing.T) {
			e, store, _, _, req := boundExecutionFixture(t)
			run, err := e.Prepare(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if transition == "claim" || transition == "save" || transition == "queue-resume" || transition == "recover" || transition == "restore-quarantine" {
				run.Status = RunStatusRunning
				if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
					t.Fatal(err)
				}
			}
			switch transition {
			case "save", "queue-resume":
				run.Status = RunStatusFailed
				if err = store.Save(t.Context(), run); err != nil {
					t.Fatal(err)
				}
				if transition == "queue-resume" {
					run, err = store.QueueResume(t.Context(), run.ID, "", true, 0)
				}
			case "interrupt":
				err = store.InterruptInput(t.Context(), run.ID, run.Generation)
			case "recover":
				err = store.Recover(t.Context())
			case "restore-quarantine":
				err = quarantineRestore(t.Context(), filepath.Join(store.Dir, "state.db"))
			}
			if err != nil {
				t.Fatal("actual run-record transition failed", transition, err)
			}
			loaded, _, err := store.Load(t.Context(), run.ID)
			if err != nil {
				t.Fatal("legitimate owner transition broke bound loading", err)
			}
			var raw []byte
			var owner string
			if err := store.db.QueryRow("SELECT record,owner FROM runs WHERE id=?", run.ID).Scan(&raw, &owner); err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil || fields["native_plan_owner"] == nil {
				t.Fatal("bound writer omitted its independent owner", transition, err)
			}
			var retained string
			if err := json.Unmarshal(fields["native_plan_owner"], &retained); err != nil || retained != owner || loaded.Owner != owner {
				t.Fatal("private retained owner differs from the actual fence", retained, owner, err)
			}
			public, err := json.Marshal(loaded)
			if err != nil || bytes.Contains(public, []byte("native_plan_owner")) || owner != "" && bytes.Contains(public, []byte(owner)) {
				t.Fatal("private owner leaked into public result JSON", err)
			}
			if _, err := store.db.Exec("UPDATE runs SET owner='foreign-owner' WHERE id=?", run.ID); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.Load(t.Context(), run.ID); err == nil {
				t.Fatal("SQL-only owner corruption passed its independent record witness")
			}
		})
	}
}

func TestNativePlanOwnerRecordRequiresCanonicalIndependentWitness(t *testing.T) {
	for _, variant := range []string{"missing", "alias", "null", "changed"} {
		t.Run(variant, func(t *testing.T) {
			e, store, _, _, req := boundExecutionFixture(t)
			run, err := e.Prepare(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			var raw, snapshot []byte
			if err := store.db.QueryRow("SELECT record,snapshot FROM runs WHERE id=?", run.ID).Scan(&raw, &snapshot); err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "missing":
				raw = bytes.Replace(raw, []byte(`,"native_plan_owner":""`), nil, 1)
			case "alias":
				raw = bytes.Replace(raw, []byte(`"native_plan_owner"`), []byte(`"NATIVE_PLAN_OWNER"`), 1)
			case "null":
				raw = bytes.Replace(raw, []byte(`"native_plan_owner":""`), []byte(`"native_plan_owner":null`), 1)
			case "changed":
				raw = bytes.Replace(raw, []byte(`"native_plan_owner":""`), []byte(`"native_plan_owner":"foreign"`), 1)
			}
			if _, _, err := decodeNativePlanCheckpoint(raw, snapshot, run.Generation, "", true); err == nil {
				t.Fatal("invalid independent owner witness passed the bound codec", variant)
			}
		})
	}
}
