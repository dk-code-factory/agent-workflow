package workflows

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestRecoveryStatementsCanceledPreparationDoesNotBlockOrPoisonReaders(t *testing.T) {
	for _, which := range []journalStatement{checkpointTaskGroupStatement, nativePlanOriginStatement, nativePlanReferencesStatement, actionAttemptsStatement, nativePlanFamilyScanStatement, nativePlanFamilyMembersStatement, nativePlanFamilyRowStatement, nativePlanSchemaStatement, nativePlanDataVersionStatement} {
		t.Run(fmt.Sprint(which), func(t *testing.T) {
			store := taskStateStore(t)
			tx, err := store.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			blocked, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			defer func() { _ = tx.Rollback(); cancel(); <-done }()
			waiting := store.db.Stats().WaitCount
			go func() { _, err := store.journalStatement(blocked, which); done <- err }()
			deadline := time.NewTimer(time.Second)
			defer deadline.Stop()
			for store.db.Stats().WaitCount == waiting {
				select {
				case <-deadline.C:
					t.Fatal("cold reader did not wait for the occupied connection")
				case <-time.After(time.Millisecond):
				}
			}
			canceled, cancelCaller := context.WithCancel(t.Context())
			cancelCaller()
			result := make(chan error, 1)
			go func() { _, err := store.journalStatement(canceled, which); result <- err }()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatal("canceled reader", err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled reader waited behind another preparation")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if _, err := store.journalStatement(t.Context(), which); err != nil {
				t.Fatal("later reader", err)
			}
		})
	}
}

func TestActionAttemptsPreparedReadObservesCurrentFamilyAndRecords(t *testing.T) {
	store := taskStateStore(t)
	root, ctx := taskStateRun(t, store, "original")
	other, _ := taskStateRun(t, store, "other")
	if _, err := store.db.ExecContext(ctx, `INSERT INTO attempts VALUES('fixture',?,'job','step',1,1,'succeeded','{}');
		INSERT INTO action_attempts VALUES('fixture',1,'{"state":"admitted"}')`, other.ID); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		records, err := store.ActionAttempts(ctx, root.ID)
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if len(records) != 0 {
				t.Fatal("unrelated or removed action returned", records)
			}
		} else if len(records) != 1 || records[0].State != want {
			t.Fatal("current action state missing", records)
		}
	}
	check("")
	if _, err := store.db.ExecContext(ctx, "UPDATE runs SET origin_id=? WHERE id=?", root.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	check("admitted")
	if _, err := store.db.ExecContext(ctx, `UPDATE action_attempts SET record='{"state":"completed"}' WHERE attempt_id='fixture'`); err != nil {
		t.Fatal(err)
	}
	check("completed")
	if _, err := store.db.ExecContext(ctx, "DELETE FROM action_attempts WHERE attempt_id='fixture'"); err != nil {
		t.Fatal(err)
	}
	check("")
}
