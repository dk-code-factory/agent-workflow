package workflows

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

type resumeReadBarrier struct {
	entered, release chan struct{}
	once             sync.Once
}

var resumeReadBarriers sync.Map

func init() {
	sqlite.MustRegisterScalarFunction("resume_read_barrier", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if value, ok := resumeReadBarriers.Load(args[1]); ok {
			barrier := value.(*resumeReadBarrier)
			barrier.once.Do(func() { close(barrier.entered); <-barrier.release })
		}
		return args[0], nil
	})
}

func TestWorkerPreflightFailurePreservesConcurrentCloseAndDelegation(t *testing.T) {
	for _, closeWorker := range []bool{false, true} {
		t.Run(fmt.Sprint("close=", closeWorker), func(t *testing.T) {
			m, req := waitFixture(t)
			stale, err := m.Get(t.Context(), req.RunID, req.WorkerID)
			if err != nil {
				t.Fatal(err)
			}
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			m.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
				close(entered)
				<-release
				return nil, nil, nil, fmt.Errorf("blocked preflight failed")
			}
			go func() { defer close(done); m.turn(t.Context(), stale, nil) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("preflight did not start")
			}
			if closeWorker {
				if err := m.Interrupt(t.Context(), req.RunID, req.WorkerID, true); err != nil {
					t.Fatal(err)
				}
			} else {
				// The parent debit is exactly the state change made by child admission.
				current := stale
				current.Remaining--
				if err := m.saveWorker(t.Context(), current); err != nil {
					t.Fatal(err)
				}
			}
			once.Do(func() { close(release) })
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("preflight did not finish")
			}
			current, err := m.Get(t.Context(), req.RunID, req.WorkerID)
			if err != nil {
				t.Fatal(err)
			}
			if closeWorker && current.Status != "closed" {
				t.Fatal("preflight reopened closed worker", current)
			}
			if !closeWorker && (current.Status != RunStatusNeedsAttention || current.Remaining != stale.Remaining-1) {
				t.Fatal("preflight restored delegated budget", current)
			}
		})
	}
}

func TestWorkerResumePreservesConcurrentChildBudget(t *testing.T) {
	m, req := waitFixture(t)
	parent, err := m.Get(t.Context(), req.RunID, req.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	parent.Status = RunStatusNeedsAttention
	if err = m.saveWorker(t.Context(), parent); err != nil {
		t.Fatal(err)
	}
	other, err := OpenSQLite(m.Store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.configureNativePlanVerifier(m.Store.nativePlanVerifier())
	childManager := &WorkerManager{Store: other, Factory: m.Factory, Limits: m.Limits}
	token := randomID()
	barrier := &resumeReadBarrier{entered: make(chan struct{}), release: make(chan struct{})}
	resumeReadBarriers.Store(token, barrier)
	defer resumeReadBarriers.Delete(token)
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(barrier.release) })
	// Pause after Resume has read its parent snapshot. A second connection can
	// commit a real child admission while this WAL reader remains suspended.
	_, err = m.Store.db.Exec(`CREATE TEMP VIEW messages AS SELECT id,worker_id,request_id,sequence,status,resume_read_barrier(record,'` + token + `') AS record FROM main.messages`)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.Resume(t.Context(), req.RunID, req.WorkerID) }()
	select {
	case <-barrier.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("resume did not read messages")
	}
	child, err := childManager.Spawn(t.Context(), WorkerSpec{RunID: req.RunID, ParentID: parent.ID, Role: parent.Role, Turns: 1})
	releaseOnce.Do(func() { close(barrier.release) })
	if err != nil {
		t.Fatal("child admission failed", err)
	}
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("resume did not finish")
	}
	// A stale WAL reader may need a retry, but must never overwrite the debit.
	if err != nil {
		if err = m.Resume(t.Context(), req.RunID, req.WorkerID); err != nil {
			t.Fatal(err)
		}
	}
	current, err := m.Get(t.Context(), req.RunID, req.WorkerID)
	if err != nil || current.Status != "idle" || current.Remaining+child.Remaining != parent.Remaining {
		t.Fatal("resume recreated delegated turns", current, child, err)
	}
}
