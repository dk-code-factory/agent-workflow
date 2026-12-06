package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type workflowWaitCurrentEngine struct {
	AgentRunner
	NativePlanEngine
	calls atomic.Int64
	deny  atomic.Bool
	ready func()
}

func (e *workflowWaitCurrentEngine) NativePlanControls(ctx context.Context, c *NativePlanCapture, raw json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	if e.deny.Load() {
		return NativePlanStructuralControls{}, nil, runtimeexec.Policy{}, nativePlanInvalid()
	}
	return e.NativePlanEngine.NativePlanControls(ctx, c, raw)
}
func (e *workflowWaitCurrentEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
	if e.deny.Load() {
		return nativePlanInvalid()
	}
	err := e.NativePlanEngine.VerifyNativePlan(ctx, c, raw, r, s)
	if e.calls.Add(1) == 2 && e.ready != nil {
		e.ready()
	}
	return err
}

type workflowWaitResult struct {
	status *DispatchWorkflowStatus
	err    error
}

func workflowWaitFixture(t *testing.T) (*taskStateService, *SQLiteStore, *Run, DispatchProvenance, *workflowWaitCurrentEngine, <-chan struct{}) {
	t.Helper()
	s, store, root, ctx, _, _ := sourceClosureEndpoint(t, true)
	_, snap, err := store.Load(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	var once sync.Once
	current := &workflowWaitCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine), ready: func() { once.Do(func() { close(ready) }) }}
	s.executor.Agents = current
	return s, store, root, *snap.Package.Dispatch, current, ready
}

func startWorkflowWait(t *testing.T, s *taskStateService, root *Run, p DispatchProvenance, ctx context.Context) <-chan workflowWaitResult {
	t.Helper()
	done := make(chan workflowWaitResult, 1)
	go func() {
		v, err := s.executor.WaitDispatcherWorkflowStatus(ctx, root.ID, root.NativePlanSHA, p)
		done <- workflowWaitResult{v, err}
	}()
	return done
}

func TestDispatcherWorkflowWaitDoesNotRepeatFullReadsWhileUnchanged(t *testing.T) {
	s, _, root, p, current, ready := workflowWaitFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := startWorkflowWait(t, s, root, p, ctx)
	<-ready
	// No cursor/transaction remains held between ticks; cancellation returns no
	// stale initial status even though the first full verification succeeded.
	time.AfterFunc(200*time.Millisecond, cancel)
	result := <-done
	if !errors.Is(result.err, context.Canceled) || result.status != nil || current.calls.Load() != 2 {
		t.Fatal("unchanged wait repeated family/read returned partial authority", current.calls.Load(), result.status, result.err)
	}
	// Every new observation must verify again; no request-wide proof escapes.
	ctx, cancel = context.WithCancel(t.Context())
	cancel()
	if v, err := s.executor.WaitDispatcherWorkflowStatus(ctx, root.ID, root.NativePlanSHA, p); !errors.Is(err, context.Canceled) || v != nil {
		t.Fatal(v, err)
	}
}

func TestDispatcherWorkflowWaitFreshlyVerifiesEveryChangedReturn(t *testing.T) {
	for _, injury := range []string{"unchanged-status", "waiting", "terminal", "owner", "family-member", "new-member", "admission", "source", "current-policy", "installed-policy", "reconnect", "external-family"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, p, current, ready := workflowWaitFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := startWorkflowWait(t, s, root, p, ctx)
			<-ready
			// Wait until the initial full observation releases the connection;
			// acquiring a separate SQL operation must not starve a live writer.
			time.Sleep(50 * time.Millisecond)
			var err error
			switch injury {
			case "waiting":
				_, err = store.db.Exec("UPDATE runs SET status='waiting',record=json_set(CAST(record AS TEXT),'$.status','waiting'),updated='input-gate' WHERE id=?", root.ID)
			case "terminal":
				_, err = store.db.Exec("UPDATE runs SET status='succeeded',record=json_set(CAST(record AS TEXT),'$.status','succeeded'),updated='terminal' WHERE id=?", root.ID)
			case "owner":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
			case "family-member":
				_, err = store.db.Exec("UPDATE runs SET snapshot='{' WHERE origin_id=? AND id<>?", root.ID, root.ID)
			case "new-member":
				_, err = store.db.Exec("INSERT INTO runs(id,status,record,snapshot,updated,origin_id,generation,owner,admitted) SELECT 'foreign-member',status,record,snapshot,updated,origin_id,generation,owner,admitted FROM runs WHERE id=?", root.ID)
			case "admission":
				_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", p.AdmissionRequestID())
			case "source":
				_, snap, loadErr := store.Load(t.Context(), root.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				dir, pathErr := store.AssetBundlePath(snap.NativePlan.Source)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				name := filepath.Join(dir, "workflows/main.yml")
				if err = os.Chmod(name, 0600); err == nil {
					err = os.WriteFile(name, []byte("foreign source"), 0600)
				}
			case "current-policy":
				current.deny.Store(true)
			case "installed-policy":
				s.executor.Agents.(*workflowWaitCurrentEngine).NativePlanEngine.(*envelopeExecutionEngine).denied = true
			case "external-family":
				other, openErr := sql.Open("sqlite", filepath.Join(store.Dir, "state.db"))
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer other.Close()
				_, err = other.Exec("UPDATE runs SET generation=generation+1 WHERE origin_id=? AND id<>?", root.ID, root.ID)
			case "reconnect":
				// With no pinned waiter connection, idle replacement is permitted.
				store.db.SetMaxIdleConns(0)
				_, err = store.db.Exec("UPDATE runs SET updated='reconnected' WHERE id=?", root.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if injury == "unchanged-status" || injury == "source" || injury == "current-policy" || injury == "installed-policy" {
				_, err = store.db.Exec("UPDATE runs SET updated='changed-root' WHERE id=?", root.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if injury == "unchanged-status" || injury == "reconnect" {
				// A fully verified bookkeeping-only change remains inside this
				// observation. It cannot become another identical RPC response.
				time.AfterFunc(400*time.Millisecond, cancel)
				result := <-done
				if !errors.Is(result.err, context.Canceled) || result.status != nil || current.calls.Load() < 4 {
					t.Fatal("identical typed payload escaped wait", injury, current.calls.Load(), result.status, result.err)
				}
				return
			}
			result := <-done
			positive := injury == "waiting" || injury == "terminal"
			if positive && (result.err != nil || result.status == nil || current.calls.Load() < 4) || !positive && (result.err == nil || result.status != nil) {
				t.Fatal("changed observation bypassed fresh proof", injury, current.calls.Load(), result.status, result.err)
			}
			if injury == "terminal" && !result.status.Terminal {
				t.Fatal("terminal change not returned")
			}
			if injury == "waiting" && result.status.Workflow.Status != RunStatusWaiting {
				t.Fatal("input-gate lifecycle change not returned")
			}
		})
	}
}

func TestDispatcherWorkflowWaitBoundsAndImmediateTerminal(t *testing.T) {
	for _, injury := range []string{"no-deadline", "expired", "foreign-root", "foreign-plan", "foreign-provenance", "oversized-family", "terminal"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, p, current, _ := workflowWaitFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			id, expected := root.ID, root.NativePlanSHA
			switch injury {
			case "no-deadline":
				ctx = context.Background()
			case "expired":
				cancel()
			case "foreign-root":
				id = reusableChildID(root.ID, "call", 1)
			case "foreign-plan":
				expected = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			case "foreign-provenance":
				p.RequestDigest = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			case "oversized-family":
				_, err := store.db.Exec("WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<4096) INSERT INTO runs(id,status,record,snapshot,updated,origin_id,generation,owner,admitted) SELECT 'extra-'||x,status,record,snapshot,updated,origin_id,generation,owner,admitted FROM n,runs WHERE runs.id=?", root.ID)
				if err != nil {
					t.Fatal(err)
				}
			case "terminal":
				_, err := store.db.Exec("UPDATE runs SET status='succeeded',record=json_set(CAST(record AS TEXT),'$.status','succeeded'),updated='terminal' WHERE id=?", root.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			value, err := s.executor.WaitDispatcherWorkflowStatus(ctx, id, expected, p)
			if injury == "terminal" {
				if err != nil || value == nil || !value.Terminal || !value.Succeeded || current.calls.Load() != 2 {
					t.Fatal(value, err, current.calls.Load())
				}
			} else if err == nil || value != nil {
				t.Fatal("invalid wait returned authority", injury, value, err)
			}
		})
	}
}
