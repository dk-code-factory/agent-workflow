package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func familyCheckpointRow(t *testing.T, store *SQLiteStore, id string) ([]byte, []byte, int64, string, string, *nativePlanRetainedCheckpoint) {
	t.Helper()
	var record, snapshot []byte
	var generation int64
	var owner, origin string
	if err := store.db.QueryRow("SELECT record,snapshot,generation,owner,origin_id FROM runs WHERE id=?", id).Scan(&record, &snapshot, &generation, &owner, &origin); err != nil {
		t.Fatal(err)
	}
	var retained *nativePlanRetainedCheckpoint
	if _, _, err := decodeNativePlanCheckpointRetained(record, snapshot, generation, owner, true, &retained); err != nil || retained == nil {
		t.Fatal("private checkpoint", err)
	}
	return record, snapshot, generation, owner, origin, retained
}

func TestNativeFamilyCheckpointReadConsumesOnlyUnexposedExactRows(t *testing.T) {
	for _, change := range []string{"unchanged", "record", "snapshot", "generation", "owner", "origin", "deleted", "canceled"} {
		t.Run(change, func(t *testing.T) {
			_, store, root, ctx, _, _ := sourceClosureEndpoint(t, true)
			record, snapshot, generation, owner, origin, original := familyCheckpointRow(t, store, root.ID)
			read := &nativePlanFamilyCheckpointRead{}
			read.retain(root.ID, record, snapshot, generation, owner, origin, original)
			var err error
			switch change {
			case "record":
				_, err = store.db.Exec("UPDATE runs SET record=? WHERE id=?", append(bytes.Clone(record), ' '), root.ID)
			case "snapshot":
				_, err = store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", append(bytes.Clone(snapshot), ' '), root.ID)
			case "generation":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
			case "owner":
				_, err = store.db.Exec("UPDATE runs SET owner='foreign' WHERE id=?", root.ID)
			case "origin":
				_, err = store.db.Exec("UPDATE runs SET origin_id='foreign' WHERE id=?", root.ID)
			case "deleted":
				_, err = store.db.Exec("DELETE FROM runs WHERE id=?", root.ID)
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if err != nil {
				t.Fatal(err)
			}
			var got *nativePlanRetainedCheckpoint
			_, _, actualOrigin, err := store.loadNativePlanFamilyCheckpoint(ctx, root.ID, read, &got)
			if change == "unchanged" {
				if err != nil || got != original || actualOrigin != origin || len(read.entries) != 0 || read.bytes != 0 {
					t.Fatal("did not consume exact owned decode", got == original, err)
				}
				// A consumed graph may be exposed to arbitrary callbacks. A second lookup
				// must independently decode, even if the database has not changed.
				got.snapshot.Definitions[got.run.WorkflowRef].Name = "callback mutation"
				var second *nativePlanRetainedCheckpoint
				if _, _, _, err = store.loadNativePlanFamilyCheckpoint(ctx, root.ID, read, &second); err != nil || second == got || second.snapshot.Definitions[second.run.WorkflowRef].Name == "callback mutation" {
					t.Fatal("exposed graph reused", err)
				}
			} else if change == "origin" {
				if err != nil || got == original || actualOrigin != "foreign" {
					t.Fatal("fresh origin column hidden", actualOrigin, err)
				}
			} else if err == nil || got != nil {
				t.Fatal("changed or canceled row accepted prior decode", change, got == original, err)
			}
		})
	}
}

func TestNativeFamilyCheckpointReadBoundsAndClearsWholeObservation(t *testing.T) {
	c := snapshotDispatchFixture(t, 2)
	member := retainedCheckpointFromCase(t, c)
	for _, bound := range []string{"bytes", "members"} {
		read := &nativePlanFamilyCheckpointRead{}
		if bound == "bytes" {
			read.bytes = maxNativePlanFamilyCheckpointBytes
		} else {
			read.entries = map[string]nativePlanFamilyCheckpoint{}
			for i := range MaxHelperFiles {
				read.entries[strings.Repeat("x", i+1)] = nativePlanFamilyCheckpoint{}
			}
		}
		read.retain("next", c.record, c.snapshot, c.generation, c.owner, "origin", member)
		if !read.disabled || len(read.entries) != 0 || read.bytes != 0 {
			t.Fatal("oversized retained observation escaped", bound)
		}
		if got, err := read.take(t.Context(), "next", c.record, c.snapshot, c.generation, c.owner, "origin"); err != nil || got != nil {
			t.Fatal("disabled observation reused checkpoint", got, err)
		}
	}
}

type familyCheckpointFactory struct {
	NativePlanVerifier
	before func() error
}

func (v *familyCheckpointFactory) PrepareNativePlanVerification(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, origin string) (NativePlanVerifier, error) {
	if err := v.before(); err != nil {
		return nil, err
	}
	if factory, ok := v.NativePlanVerifier.(NativePlanVerifierFactory); ok {
		return factory.PrepareNativePlanVerification(ctx, c, raw, origin)
	}
	return v.NativePlanVerifier, nil
}

func TestNativeFamilyCheckpointReadRechecksAfterClassification(t *testing.T) {
	for _, injury := range []string{"corrupt-member", "delete-member", "move-member", "source", "cancel", "verifier-refusal"} {
		t.Run(injury, func(t *testing.T) {
			_, store, root, ctx, ac, _ := sourceClosureEndpoint(t, true)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			original := store.nativePlanVerifier()
			verifier := &familyCheckpointFactory{NativePlanVerifier: original, before: func() error {
				var err error
				switch injury {
				case "corrupt-member":
					_, err = store.db.Exec("UPDATE runs SET snapshot='{' WHERE id=?", ac.RunID)
				case "delete-member":
					_, err = store.db.Exec("DELETE FROM runs WHERE id=?", ac.RunID)
				case "move-member":
					_, err = store.db.Exec("UPDATE runs SET origin_id='foreign' WHERE id=?", ac.RunID)
				case "source":
					_, err = store.db.Exec("DELETE FROM run_helper_assets WHERE run_id=?", ac.RunID)
				case "cancel":
					cancel()
				case "verifier-refusal":
					return errors.New("deliberate current policy refusal")
				}
				return err
			}}
			if err := store.verifyNativePlan(ctx, root.ID, verifier); err == nil {
				t.Fatal("retained classification authorized changed family", injury)
			}
		})
	}
}
