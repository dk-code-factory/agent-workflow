package workflows

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func TestNativeHandleRecoveryReauditsCleanupAfterOwnerChangeAndRestart(t *testing.T) {
	var original ActionContext
	e, store, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		original = ac
		out, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, true)
		if err != nil || !out.Finalized {
			return fmt.Errorf("original close: %v", err)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil {
		t.Fatal(run, err)
	}
	backup := filepath.Join(t.TempDir(), "native-handles.db")
	owner, err := ownership.Own(store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Backup(ctx, backup, owner); err != nil {
		t.Fatal(err)
	}
	owner.Close()
	db, err := openBackupSource(ctx, backup)
	if err != nil {
		t.Fatal(err)
	}
	var fences int
	if err = db.QueryRow("SELECT count(*) FROM native_handle_workers").Scan(&fences); err != nil || fences != 3 {
		t.Fatal("backup lost fences", fences, err)
	}
	db.Close()
	run.Status = RunStatusInterrupted
	if err = store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(ctx, run.ID, "native-handles-recovery", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = RunStatusRunning
	if err = store.Claim(ctx, resumed, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx = fenceContext(ctx, resumed)
	// Reopen the exact same SQLite workspace and use a fresh manager with no
	// in-memory join channels. Durable closed status alone cannot pass cleanup.
	fresh, err := OpenSQLite(store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	fresh.configureNativePlanVerifier(store.currentNativePlanVerifier())
	manager := &WorkerManager{Store: fresh, Factory: e.Workers.Factory, Slots: e.Slots}
	if err = manager.Init(ctx); err != nil {
		t.Fatal(err)
	}
	copy := *e
	copy.Store = fresh
	copy.Workers = manager
	s, err := copy.newTaskStateService(ctx)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	defer s.close()
	invocation := &helperInvocation{helperCoordinate(original), "reconcile"}
	read, err := s.nativeHandles(ctx, invocation, false)
	if err != nil || !read.Finalized || read.CurrentRun.RuntimeOwner.Generation <= original.Generation {
		t.Fatal(read, err)
	}
	message := read.Handles[0].Messages[0]
	cleanup := runtimeexec.Record{ID: randomID(), RunID: run.ID, Generation: resumed.Generation, Owner: resumed.Owner, LogicalID: message.MessageID, Kind: "worker", State: "running"}
	if err = fresh.AdmitInvocation(ctx, cleanup); err != nil {
		t.Fatal(err)
	}
	if out, err := s.nativeHandles(ctx, invocation, true); err == nil || out != nil {
		t.Fatal("closed restored status hid active runtime", out, err)
	}
	cleanup.State = "cleaned"
	if err = fresh.UpdateInvocation(ctx, cleanup); err != nil {
		t.Fatal(err)
	}
	out, err := s.nativeHandles(ctx, invocation, true)
	if err != nil || !out.Finalized || out.ScopeDigest != read.ScopeDigest {
		t.Fatal(out, err)
	}
	if _, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID); err != nil {
		t.Fatal(err)
	}
	if out, err = s.nativeHandles(ctx, invocation, true); err == nil || out != nil {
		t.Fatal("stale recovered owner retained finalization", out, err)
	}
}

func TestNativeHandleSchemaMigrationPreservesHistoryAndBackup(t *testing.T) {
	s := retainedAssetStore(t)
	run, _ := taskStateRun(t, s, "")
	if _, err := s.db.Exec("DROP TABLE native_handle_workers; DROP TABLE native_handle_jobs; DROP TABLE native_handle_scopes; PRAGMA user_version=14"); err != nil {
		t.Fatal(err)
	}
	var before []byte
	if err := s.db.QueryRow("SELECT record FROM runs WHERE id=?", run.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	owner, err := ownership.Own(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err = s.Migrate(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	var after []byte
	if err = s.db.QueryRow("SELECT record FROM runs WHERE id=?", run.ID).Scan(&after); err != nil || string(before) != string(after) {
		t.Fatal("migration rewrote original evidence", err)
	}
	backup, err := openBackupSource(t.Context(), filepath.Join(s.Dir, "state.pre-v15.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var version int
	if err = backup.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 14 {
		t.Fatal(version, err)
	}
	if _, err = os.Stat(filepath.Join(s.Dir, "state.pre-v15.db")); err != nil {
		t.Fatal(err)
	}
}

func TestNativeHandleRecoveredTaskAliasesPreservePhysicalHistory(t *testing.T) {
	checked := false
	stage := strings.Replace(nativeHandleStage, "input: {exact: 9007199254740993}", "input: {exact: 9007199254740993}, output: {schema: {type: object}, repair-attempts: 0}", 1)
	e, store, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		out, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, true)
		if err != nil {
			return err
		}
		owners := map[string]HelperNativeHandle{}
		aliases := 0
		messages := 0
		for _, handle := range out.Handles {
			owners[handle.AttemptID] = handle
			messages += len(handle.Messages)
			if handle.MessageOwnerAttemptID != handle.AttemptID {
				aliases++
				if len(handle.Messages) != 0 {
					return fmt.Errorf("recovered alias duplicated actual message")
				}
			}
		}
		for _, handle := range out.Handles {
			if handle.MessageOwnerAttemptID != handle.AttemptID {
				owner, ok := owners[handle.MessageOwnerAttemptID]
				if !ok || owner.AttemptStatus != RunStatusRunning || owner.Agent != handle.Agent || len(owner.Messages) != 1 {
					return fmt.Errorf("original incomplete task history was rewritten or omitted")
				}
			}
		}
		if !out.Finalized || aliases != 1 || messages != 3 || len(out.Handles) != 4 {
			return fmt.Errorf("recovered attempt alias coverage differs: %+v", out)
		}
		checked = true
		return nil
	}, stage)
	if _, err := store.db.Exec(`CREATE TRIGGER native_handle_lost_completion BEFORE UPDATE OF status ON attempts WHEN OLD.step_id='first' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'fixture lost native terminal write'); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err == nil || run == nil || checked {
		t.Fatal("original completion fault missing", run, err)
	}
	if _, err = store.db.Exec("DROP TRIGGER native_handle_lost_completion"); err != nil {
		t.Fatal(err)
	}
	resumed, err := e.Resume(ctx, run.ID, nil, true)
	if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || !checked {
		t.Fatal(resumed, checked, err)
	}
}
