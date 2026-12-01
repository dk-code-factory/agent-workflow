package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/operational"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Only the delay is synthetic. Capture, exact runtime comparison, preparation,
// readiness, storage and scheduler ownership use the production implementations.
type delayedDispatcherRunner struct {
	*clirunner.Runner
	phase   string
	armed   atomic.Bool
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (r *delayedDispatcherRunner) wait(ctx context.Context) {
	close(r.entered)
	select {
	case <-r.release:
	case <-ctx.Done():
	}
}

func (r *delayedDispatcherRunner) InspectPlanRuntime(ctx context.Context, q clirunner.PlanAdmissionRequest) clirunner.PlanAdmissionReport {
	if r.phase == "capture" && r.armed.CompareAndSwap(true, false) {
		r.wait(ctx)
	}
	return r.Runner.InspectPlanRuntime(ctx, q)
}

func (r *delayedDispatcherRunner) NativePlanControls(ctx context.Context, c *workflows.NativePlanCapture, raw json.RawMessage) (workflows.NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	// Capture compares controls once; the second comparison is inside Prepare,
	// after readiness, queue capacity and the durable one-shot reservation.
	if r.phase == "prepare" && r.armed.Load() && r.calls.Add(1) == 2 {
		r.armed.Store(false)
		r.wait(ctx)
	}
	return r.Runner.NativePlanControls(ctx, c, raw)
}

func readinessSession(t *testing.T, installed, workspace string) plugins.DispatchSessionIntent {
	t.Helper()
	i := pureSession(t, installed, workspace)
	i.Intent.Inputs = map[string]any{"mode": "validation"}
	i.ResultJob, i.ResultStep = "work", "result"
	return i
}

func TestDispatcherSlowAdmissionKeepsSchedulerLiveAndOwnershipExclusive(t *testing.T) {
	requirePureTestIdentity(t)
	for _, phase := range []string{"capture", "prepare"} {
		t.Run(phase, func(t *testing.T) {
			workspace := sessionWorkspace(t)
			installed := installedSessionPackage(t)
			var delayed *delayedDispatcherRunner
			s, client, stop := startSessionControllerConfigured(t, workspace, func(e *workflows.Executor) {
				delayed = &delayedDispatcherRunner{Runner: e.Agents.(*clirunner.Runner), phase: phase, entered: make(chan struct{}), release: make(chan struct{})}
				e.Agents = delayed
			})
			if err := os.MkdirAll(filepath.Join(workspace, "workflows"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workspace, "workflows", "queued.yml"), []byte("jobs: {work: {steps: [{uses: input/wait, with: {prompt: q, evidence-id: e}}]}}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var waiting workflows.Run
			if err := client.Call(t.Context(), "POST", "/runs", StartRequest{Ref: "workflows/queued.yml"}, &waiting); err != nil {
				t.Fatal(err)
			}
			awaitDispatcherSessionStatus(t, client, waiting.ID, workflows.RunStatusWaiting)
			gates := controllerGates(t, client, waiting.ID)
			if len(gates) != 1 {
				t.Fatal("waiting fixture has no original gate", gates)
			}
			i := readinessSession(t, installed, workspace)
			plan, err := s.InspectDispatcherPlan(t.Context(), i)
			if err != nil || !plan.Bound {
				t.Fatal("fixture plan is not bound", plan, err)
			}
			i.ExpectedIdentity = plan.Identity
			delayed.armed.Store(true)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			type result struct {
				projection *workflows.DispatchProjection
				err        error
			}
			started := make(chan result, 1)
			startDone := make(chan struct{})
			go func() {
				defer close(startDone)
				p, err := s.StartDispatcherSession(ctx, i)
				started <- result{p, err}
			}()
			defer func() {
				cancel()
				select {
				case <-startDone:
				case <-time.After(3 * time.Second):
					t.Error("admission did not stop after cancellation")
				}
			}()
			select {
			case <-delayed.entered:
			case got := <-started:
				t.Fatal("admission returned before the controlled delay", got.err)
			case <-ctx.Done():
				t.Fatal("admission did not reach delay", ctx.Err())
			}
			// Exercise queued-run ownership as well as continuation admission:
			// this ready work must remain queued while admission holds s.mu.
			queued, err := s.Executor.Prepare(ctx, workflows.RunRequest{Ref: "workflows/queued.yml"})
			if err != nil {
				t.Fatal(err)
			}
			answer := workflows.ExternalInputAnswer{AnswerID: "answer", EvidenceID: "e", Value: json.RawMessage(`"accepted"`)}
			if err := client.Call(ctx, "POST", "/runs/"+waiting.ID+"/inputs/"+gates[0].ID+"/answer", answer, nil); err != nil {
				t.Fatal(err)
			}
			duplicate := make(chan result, 1)
			duplicateDone := make(chan struct{})
			go func() {
				defer close(duplicateDone)
				p, err := s.StartDispatcherSession(ctx, i)
				duplicate <- result{p, err}
			}()
			defer func() {
				cancel()
				select {
				case <-duplicateDone:
				case <-time.After(3 * time.Second):
					t.Error("duplicate admission did not stop after cancellation")
				}
			}()
			// Cross the production stale interval without altering the heartbeat
			// clock or threshold. A blocking scheduler fails this assertion.
			timer := time.NewTimer(6 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if report := s.readiness(ctx); !report.Ready || report.Checks["scheduler"] != "ok" {
				t.Fatal("admission starved its scheduler", report)
			}
			if run, _, err := s.Store.Load(ctx, queued.ID); err != nil || run.Status != workflows.RunStatusQueued {
				t.Fatal("scheduler escaped admission ownership", run, err)
			}
			if run, _, err := s.Store.Load(ctx, waiting.ID); err != nil || run.Status != workflows.RunStatusWaiting || run.Generation != waiting.Generation {
				t.Fatal("continuation escaped admission ownership", run, err)
			}
			select {
			case got := <-duplicate:
				t.Fatal("concurrent admission escaped ownership", got)
			default:
			}
			close(delayed.release)
			var admitted result
			select {
			case admitted = <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if admitted.err != nil || admitted.projection == nil {
				t.Fatal("healthy delayed admission rejected", admitted.err)
			}
			select {
			case got := <-duplicate:
				if got.err != nil || got.projection == nil || got.projection.RunID != admitted.projection.RunID {
					t.Fatal("duplicate admission changed original decision", got)
				}
			case <-ctx.Done():
				t.Fatal("duplicate admission did not reconcile", ctx.Err())
			}
			// Treat the initial response as lost. Reopen and retry the same intent;
			// the original run must remain authoritative without another provider turn.
			awaitDispatcherSessionStatus(t, client, admitted.projection.RunID, workflows.RunStatusSucceeded)
			awaitDispatcherSessionStatus(t, client, queued.ID, workflows.RunStatusWaiting)
			awaitDispatcherSessionStatus(t, client, waiting.ID, workflows.RunStatusSucceeded)
			if run, _, err := s.Store.Load(ctx, waiting.ID); err != nil || run.Generation != waiting.Generation+1 {
				t.Fatal("deferred continuation did not resume exactly once", run, err)
			}
			stop()
			s, client, stop = startSessionController(t, workspace)
			defer stop()
			retained, err := s.StartDispatcherSession(ctx, i)
			if err != nil || retained.RunID != admitted.projection.RunID {
				t.Fatal("reopen replaced original session", retained, err)
			}
			if effects, err := os.ReadFile(filepath.Join(workspace, "provider-effects")); err != nil || string(effects) != "effect\n" {
				t.Fatal("duplicate/reopen dispatched extra turns", string(effects), err)
			}
			if runs, err := s.Store.List(ctx); err != nil || len(runs) != 3 {
				t.Fatal("duplicate/reopen admitted replacement runs", runs, err)
			}
		})
	}
}

func TestDispatcherReadinessStillRejectsEveryUnavailablePrerequisite(t *testing.T) {
	requirePureTestIdentity(t)
	installed := installedSessionPackage(t)
	for _, check := range []string{"scheduler", "storage", "cleanup", "state_permissions", "state_capacity", "temporary_capacity", "temporary_write"} {
		t.Run(check, func(t *testing.T) {
			workspace := sessionWorkspace(t)
			store, err := workflows.OpenSQLite(filepath.Join(workspace, ".agent-workflow"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			cfg, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
			if err != nil {
				t.Fatal(err)
			}
			s := &Server{Dir: store.Dir, Store: store, MaxQueued: 4, Executor: &workflows.Executor{Store: store, WorkspaceDir: workspace, Agents: &clirunner.Runner{Config: cfg, Workspace: workspace}}}
			s.schedulerHeartbeat.Store(time.Now().UnixNano())
			if report := s.readiness(t.Context()); !report.Ready {
				t.Fatal("fixture was not initially ready", report)
			}
			i := readinessSession(t, installed, workspace)
			plan, err := s.InspectDispatcherPlan(t.Context(), i)
			if err != nil || !plan.Bound {
				t.Fatal("fixture plan is not bound", plan, err)
			}
			i.ExpectedIdentity = plan.Identity
			switch check {
			case "scheduler":
				// No scheduler loop runs in this fixture; its actual heartbeat is
				// stale, and admission must never publish a replacement heartbeat.
				s.schedulerHeartbeat.Store(time.Now().Add(-6 * time.Second).UnixNano())
			case "storage":
				store.Close()
			case "cleanup":
				db, err := sql.Open("sqlite", filepath.Join(store.Dir, "state.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err = db.Exec(`INSERT INTO runs(id,status,record,snapshot,updated) VALUES('fixture','queued','{}','{}',0)`); err != nil {
					t.Fatal(err)
				}
				if _, err = db.Exec(`INSERT INTO invocations(id,run_id,generation,state,record,updated) VALUES('fixture','fixture',0,'uncertain','{}',0)`); err != nil {
					t.Fatal(err)
				}
			case "state_permissions":
				if err := os.Chmod(store.Dir, 0755); err != nil {
					t.Fatal(err)
				}
			case "state_capacity":
				maximum := uint64(math.MaxUint64)
				s.Operational.MinFreeBytes = &maximum
			case "temporary_capacity":
				s.Operational.TempDirectory = filepath.Join(workspace, "missing")
			case "temporary_write":
				// A regular file has filesystem capacity but cannot contain a temp
				// file, including when tests run as root.
				s.Operational.TempDirectory = filepath.Join(workspace, "agents.yml")
			}
			report := s.readiness(t.Context())
			if report.Ready || report.Checks[check] == "ok" {
				t.Fatal("unavailable prerequisite was waived", check, report)
			}
			if _, err := s.StartDispatcherSession(t.Context(), i); err == nil {
				t.Fatal("dispatcher admitted with unavailable prerequisite", check)
			} else if check != "storage" && !errors.Is(err, operational.ErrUnavailable) {
				t.Fatal("admission failed before the expected readiness check", check, err)
			}
			if _, err := os.Stat(filepath.Join(store.Dir, "dispatcher-starts")); !os.IsNotExist(err) {
				t.Fatal("readiness rejection consumed one-shot start", err)
			}
			if _, err := os.Stat(filepath.Join(workspace, "provider-effects")); !os.IsNotExist(err) {
				t.Fatal("unready admission reached provider fixture", err)
			}
		})
	}
}

func TestDispatcherCanceledPreparationRetainsOneShotDecision(t *testing.T) {
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	installed := installedSessionPackage(t)
	var delayed *delayedDispatcherRunner
	s, _, stop := startSessionControllerConfigured(t, workspace, func(e *workflows.Executor) {
		delayed = &delayedDispatcherRunner{Runner: e.Agents.(*clirunner.Runner), phase: "prepare", entered: make(chan struct{}), release: make(chan struct{})}
		e.Agents = delayed
	})
	i := readinessSession(t, installed, workspace)
	plan, err := s.InspectDispatcherPlan(t.Context(), i)
	if err != nil || !plan.Bound {
		t.Fatal("fixture plan is not bound", plan, err)
	}
	i.ExpectedIdentity = plan.Identity
	delayed.armed.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.StartDispatcherSession(ctx, i); done <- err }()
	select {
	case <-delayed.entered:
	case <-ctx.Done():
		t.Fatal("preparation did not reach cancellation boundary", ctx.Err())
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled preparation admitted work")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled preparation retained controller ownership")
	}
	assertRetained := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := s.StartDispatcherSession(ctx, i); err == nil || !strings.Contains(err.Error(), "dispatcher start uncertain") {
			t.Fatal("uncertain start was replaced after canceled preparation", err)
		}
		if runs, err := s.Store.List(ctx); err != nil || len(runs) != 0 {
			t.Fatal("canceled/retried preparation admitted a run", runs, err)
		}
		if report := s.readiness(ctx); !report.Ready {
			t.Fatal("cancellation left controller unavailable", report)
		}
	}
	assertRetained()
	stop()
	s, _, stop = startSessionController(t, workspace)
	defer stop()
	assertRetained()
	if _, err := os.Stat(filepath.Join(workspace, "provider-effects")); !os.IsNotExist(err) {
		t.Fatal("canceled preparation dispatched a provider turn", err)
	}
}

type stalledSchedulerLog struct {
	entered     chan struct{}
	release     chan struct{}
	enteredOnce atomic.Bool
}

func (h *stalledSchedulerLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *stalledSchedulerLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *stalledSchedulerLog) WithGroup(string) slog.Handler            { return h }
func (h *stalledSchedulerLog) Handle(context.Context, slog.Record) error {
	if h.enteredOnce.CompareAndSwap(false, true) {
		close(h.entered)
	}
	<-h.release
	return nil
}

func TestDispatcherRejectsGenuinelyStalledScheduler(t *testing.T) {
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	installed := installedSessionPackage(t)
	store, err := workflows.OpenSQLite(filepath.Join(workspace, ".agent-workflow"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
	if err != nil {
		t.Fatal(err)
	}
	log := &stalledSchedulerLog{entered: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	s := &Server{Dir: store.Dir, Store: store, MaxQueued: 4, Logger: slog.New(log), ctx: ctx, wake: make(chan struct{}, 1), Executor: &workflows.Executor{Store: store, WorkspaceDir: workspace, Agents: &clirunner.Runner{Config: cfg, Workspace: workspace}}}
	s.schedulerHeartbeat.Store(time.Now().UnixNano())
	i := readinessSession(t, installed, workspace)
	plan, err := s.InspectDispatcherPlan(t.Context(), i)
	if err != nil || !plan.Bound {
		cancel()
		t.Fatal("fixture plan is not bound", plan, err)
	}
	i.ExpectedIdentity = plan.Identity
	// A disposable schema fault reaches the scheduler's error logger without
	// failing its storage/cleanup readiness probes. Hold that real loop in the
	// logger to distinguish a stopped scheduler from busy admission ownership.
	db, err := sql.Open("sqlite", filepath.Join(store.Dir, "state.db"))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("DROP TABLE input_controls"); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); s.loop() }()
	defer func() {
		cancel()
		close(log.release)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("stalled scheduler did not stop after release")
		}
	}()
	s.wake <- struct{}{}
	select {
	case <-log.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not reach controlled stall")
	}
	heartbeat := s.schedulerHeartbeat.Load()
	<-time.After(6 * time.Second)
	report := s.readiness(t.Context())
	if report.Ready || report.Checks["scheduler"] != "stale" {
		t.Fatal("stalled scheduler was reported healthy", report)
	}
	for check, status := range report.Checks {
		if check != "scheduler" && status != "ok" {
			t.Fatal("fixture failed an unrelated prerequisite", check, report)
		}
	}
	if _, err := s.StartDispatcherSession(t.Context(), i); !errors.Is(err, operational.ErrUnavailable) {
		t.Fatal("stalled scheduler admitted a session", err)
	}
	if s.schedulerHeartbeat.Load() != heartbeat {
		t.Fatal("admission published an artificial scheduler heartbeat")
	}
}
