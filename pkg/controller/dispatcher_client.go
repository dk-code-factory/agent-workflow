package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

var errDispatcherBoundaryController = errors.New("dispatcher captured boundary requires its configured controller")

// DispatcherSessionOperations installs the actual typed controller transport
// and read-only retained-engine bootstrap. ensure only starts/verifies the
// workspace controller; no host code can select its path or provider settings.
func DispatcherSessionOperations(dir, workspace string, ensure func(context.Context) error) plugins.DispatcherOperations {
	client := NewClient(dir)
	open := func(ctx context.Context, i plugins.DispatchSessionIntent) (*Server, func(), error) {
		if err := i.Validate(true); err != nil {
			return nil, nil, err
		}
		if i.Intent.Scope.Workspace != filepath.Clean(workspace) {
			return nil, nil, fmt.Errorf("dispatcher workspace differs")
		}
		if _, err := os.Stat(filepath.Join(dir, "state.db")); err != nil {
			if os.IsNotExist(err) {
				return nil, nil, sql.ErrNoRows
			}
			return nil, nil, err
		}
		store, err := workflows.OpenSQLiteInspection(dir)
		if err != nil {
			return nil, nil, err
		}
		fail := func(err error) (*Server, func(), error) { store.Close(); return nil, nil, err }
		bound, err := store.DispatchSessionExecution(ctx, i.Provenance().AdmissionRequestID(), i.ExpectedIdentity)
		if err != nil {
			return fail(err)
		}
		runner, err := clirunner.NativePlanRunner(ctx, bound)
		if err != nil {
			return fail(err)
		}
		if envelope := bound.Capture.Record().Selection.Envelope; envelope != nil && envelope.BoundaryIdentity != "" {
			return fail(errDispatcherBoundaryController)
		}
		e := &workflows.Executor{Store: store, WorkspaceDir: workspace, Agents: runner, CommandExecution: runner.Config.CommandExecutionPolicy(), Workers: &workflows.WorkerManager{Store: store}}
		if err = e.ConfigureNativePlanVerification(); err != nil {
			return fail(err)
		}
		return &Server{Dir: dir, Store: store, Executor: e}, func() { store.Close() }, nil
	}
	inspect := func(ctx context.Context, i plugins.DispatchSessionIntent) (*plugins.DispatchPlanEvidence, error) {
		if i.ExpectedPureIdentity != "" {
			if i.Intent.Scope.Workspace != filepath.Clean(workspace) {
				return nil, fmt.Errorf("dispatcher workspace differs")
			}
			// Reject structural drift before even ensuring the controller. The
			// controller independently repeats this comparison at admission.
			if _, err := plugins.InspectDispatchPlanPure(ctx, i); err != nil {
				return nil, err
			}
		}
		if ensure == nil {
			return nil, fmt.Errorf("controller bootstrap unavailable")
		}
		if err := ensure(ctx); err != nil {
			return nil, err
		}
		var result plugins.DispatchPlanEvidence
		err := client.Call(ctx, "POST", "/dispatcher/inspect-plan", i, &result)
		return &result, err
	}
	lookup := func(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
		s, close, err := open(ctx, i)
		if errors.Is(err, errDispatcherBoundaryController) {
			if ensure == nil {
				return nil, err
			}
			if err = ensure(ctx); err != nil {
				return nil, err
			}
			var result struct {
				Found    bool                          `json:"found"`
				Retained *workflows.DispatchProjection `json:"retained"`
			}
			if err = client.Call(ctx, "POST", "/dispatcher/lookup-session", i, &result); err != nil {
				return nil, err
			}
			if !result.Found {
				return nil, sql.ErrNoRows
			}
			return result.Retained, nil
		}
		if err != nil {
			return nil, err
		}
		defer close()
		return s.LookupDispatcherSession(ctx, i)
	}

	return plugins.DispatcherOperations{
		InspectPlan:   inspect,
		LookupSession: lookup,
		StartSession: func(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			// The actual controller recaptures current sources and derives its
			// execution-boundary identity before reconciliation or a new send.
			evidence, err := inspect(ctx, i)
			if err != nil {
				return nil, err
			}
			if !evidence.Bound || evidence.Identity != i.ExpectedIdentity {
				return nil, fmt.Errorf("dispatcher captured plan identity differs")
			}

			p, err := lookup(ctx, i)
			if err == nil {
				return p, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if ensure == nil {
				return nil, fmt.Errorf("controller bootstrap unavailable")
			}
			if err = ensure(ctx); err != nil {
				return nil, err
			}
			if err = plugins.ReserveDispatchSessionStart(dir, "transport", i); err != nil {
				return nil, err
			}
			var result workflows.DispatchProjection
			err = client.Call(ctx, "POST", "/dispatcher/start-session", i, &result)
			return &result, err
		},
		SessionResult: func(ctx context.Context, read plugins.DispatchSessionRead) (*workflows.DispatchSessionResult, error) {
			s, close, err := open(ctx, read.Session)
			if errors.Is(err, errDispatcherBoundaryController) {
				if ensure == nil {
					return nil, err
				}
				if err = ensure(ctx); err != nil {
					return nil, err
				}
				var result workflows.DispatchSessionResult
				err = client.Call(ctx, "POST", "/dispatcher/session-result", read, &result)
				return &result, err
			}
			if err != nil {
				return nil, err
			}
			defer close()
			p, err := s.LookupDispatcherSession(ctx, read.Session)
			if err != nil {
				return nil, err
			}
			if p.RunID != read.RunID {
				return nil, fmt.Errorf("dispatcher result run differs")
			}
			return s.Store.DispatchSessionResult(ctx, read.RunID, read.Session.ExpectedIdentity, read.Session.Provenance())
		},
		ReadGates: func(ctx context.Context, read plugins.DispatchSessionRead) (*workflows.DispatchGateProjection, error) {
			s, close, err := open(ctx, read.Session)
			if errors.Is(err, errDispatcherBoundaryController) {
				if ensure == nil {
					return nil, err
				}
				if err = ensure(ctx); err != nil {
					return nil, err
				}
				var result workflows.DispatchGateProjection
				err = client.Call(ctx, "POST", "/dispatcher/read-gates", read, &result)
				return &result, err
			}
			if err != nil {
				return nil, err
			}
			defer close()
			p, err := s.LookupDispatcherSession(ctx, read.Session)
			if err != nil {
				return nil, err
			}
			if p.RunID != read.RunID {
				return nil, fmt.Errorf("dispatcher gate run differs")
			}
			gates, err := s.Store.DispatchSessionGates(ctx, read.RunID, read.Session.ExpectedIdentity, read.Session.Provenance())
			if err != nil {
				return nil, err
			}
			return &workflows.DispatchGateProjection{Version: 1, Session: p, PlanIdentity: read.Session.ExpectedIdentity, Gates: gates}, nil
		},
	}
}
