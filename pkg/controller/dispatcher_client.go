package controller

import (
	"context"
	"database/sql"
	"encoding/json"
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
		if i.Purpose == "workflow" && i.ExpectedPureIdentity == "" {
			return nil, fmt.Errorf("enclosing workflow requires exact pure plan identity")
		}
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
		endpoint, payload, err := dispatcherBoundPayload("inspect-plan", i)
		if err != nil {
			return nil, err
		}
		err = client.Call(ctx, "POST", endpoint, payload, &result)
		return &result, err
	}
	lookup := func(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
		if i.Purpose == "workflow" {
			bounded, cancel := client.dispatcherWorkflowReadContext(ctx)
			defer cancel()
			ctx = bounded
		}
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
			endpoint, payload, payloadErr := dispatcherBoundPayload("lookup-session", i)
			if payloadErr != nil {
				return nil, payloadErr
			}
			if i.Purpose == "workflow" {
				err = client.callDispatcherWorkflowRead(ctx, endpoint, payload, &result, i.Intent.Scope)
			} else {
				err = client.Call(ctx, "POST", endpoint, payload, &result)
			}
			if err != nil {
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
		return s.lookupDispatcherBound(ctx, i)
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
			endpoint, payload, err := dispatcherBoundPayload("start-session", i)
			if err != nil {
				return nil, err
			}
			err = client.CallDispatcher(ctx, "POST", endpoint, payload, &result, i.Intent.Scope)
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
			p, err := s.lookupDispatcherBound(ctx, read.Session)
			if err != nil {
				return nil, err
			}
			if p.RunID != read.RunID {
				return nil, fmt.Errorf("dispatcher result run differs")
			}
			return s.Store.DispatchSessionResult(ctx, read.RunID, read.Session.ExpectedIdentity, read.Session.Provenance())
		},
		IdentityCaptureResult: func(ctx context.Context, read plugins.DispatchSessionRead) (*workflows.DispatchIdentityCaptureResult, error) {
			if _, err := read.Session.IdentityCaptureIntent(); err != nil {
				return nil, err
			}
			server, close, err := open(ctx, read.Session)
			if errors.Is(err, errDispatcherBoundaryController) {
				if ensure == nil {
					return nil, err
				}
				if err = ensure(ctx); err != nil {
					return nil, err
				}
				endpoint, payload, err := dispatcherBoundReadPayload("read-identity-capture-result", read)
				if err != nil {
					return nil, err
				}
				var result workflows.DispatchIdentityCaptureResult
				err = client.Call(ctx, "POST", endpoint, payload, &result)
				return &result, err
			}
			if err != nil {
				return nil, err
			}
			defer close()
			projection, err := server.lookupDispatcherBound(ctx, read.Session)
			if err != nil {
				return nil, err
			}
			if projection.RunID != read.RunID {
				return nil, fmt.Errorf("identity capture result run differs")
			}
			return server.Store.DispatchIdentityCaptureResult(ctx, read.RunID, read.Session.ExpectedIdentity, read.Session.Provenance())
		},
		WorkflowStatus: func(ctx context.Context, read plugins.DispatchSessionRead) (*workflows.DispatchWorkflowStatus, error) {
			if _, err := read.Session.WorkflowIntent(); err != nil {
				return nil, err
			}
			ctx, cancel := client.dispatcherWorkflowReadContext(ctx)
			defer cancel()
			s, close, err := open(ctx, read.Session)
			if errors.Is(err, errDispatcherBoundaryController) {
				if ensure == nil {
					return nil, err
				}
				if err = ensure(ctx); err != nil {
					return nil, err
				}
				endpoint, payload, err := dispatcherBoundReadPayload("workflow-status", read)
				if err != nil {
					return nil, err
				}
				var result workflows.DispatchWorkflowStatus
				err = client.callDispatcherWorkflowRead(ctx, endpoint, payload, &result, read.Session.Intent.Scope)
				return &result, err
			}
			if err != nil {
				return nil, err
			}
			defer close()
			expected, err := s.dispatcherWorkflowReadExpected(ctx, read.Session)
			if err != nil {
				return nil, err
			}
			return s.Executor.ReadDispatcherWorkflowStatus(ctx, read.RunID, expected)
		},
		WaitWorkflowStatus: func(ctx context.Context, read plugins.DispatchSessionRead) (*workflows.DispatchWorkflowStatus, error) {
			if _, err := read.Session.WorkflowIntent(); err != nil {
				return nil, err
			}
			s, close, err := open(ctx, read.Session)
			if errors.Is(err, errDispatcherBoundaryController) {
				if ensure == nil {
					return nil, err
				}
				if err = ensure(ctx); err != nil {
					return nil, err
				}
				endpoint, payload, err := dispatcherBoundReadPayload("wait-workflow-status", read)
				if err != nil {
					return nil, err
				}
				var result workflows.DispatchWorkflowStatus
				err = client.callDispatcherStatusWait(ctx, endpoint, payload, &result, read.Session.Intent.Scope)
				return &result, err
			}
			if err != nil {
				return nil, err
			}
			defer close()
			expected, err := s.dispatcherWorkflowReadExpected(ctx, read.Session)
			if err != nil {
				return nil, err
			}
			if _, present := ctx.Deadline(); !present {
				return s.Executor.ReadDispatcherWorkflowStatus(ctx, read.RunID, expected)
			}
			return s.Executor.WaitDispatcherWorkflowRead(ctx, read.RunID, expected)
		},
		WorkflowResult: func(ctx context.Context, read plugins.DispatchSessionRead) (*workflows.DispatchWorkflowResult, error) {
			if _, err := read.Session.WorkflowIntent(); err != nil {
				return nil, err
			}
			ctx, cancel := client.dispatcherWorkflowReadContext(ctx)
			defer cancel()
			s, close, err := open(ctx, read.Session)
			if errors.Is(err, errDispatcherBoundaryController) {
				if ensure == nil {
					return nil, err
				}
				if err = ensure(ctx); err != nil {
					return nil, err
				}
				endpoint, payload, err := dispatcherBoundReadPayload("read-workflow-result", read)
				if err != nil {
					return nil, err
				}
				var result workflows.DispatchWorkflowResult
				err = client.callDispatcherWorkflowRead(ctx, endpoint, payload, &result, read.Session.Intent.Scope)
				return &result, err
			}
			if err != nil {
				return nil, err
			}
			defer close()
			expected, err := s.dispatcherWorkflowReadExpected(ctx, read.Session)
			if err != nil {
				return nil, err
			}
			return s.Executor.ReadDispatcherWorkflowResult(ctx, read.RunID, expected)
		},
		ReadGates: func(ctx context.Context, read plugins.DispatchSessionRead) (*workflows.DispatchGateProjection, error) {
			if read.Session.Purpose == "workflow" {
				bounded, cancel := client.dispatcherWorkflowReadContext(ctx)
				defer cancel()
				ctx = bounded
			}
			s, close, err := open(ctx, read.Session)
			if errors.Is(err, errDispatcherBoundaryController) {
				if ensure == nil {
					return nil, err
				}
				if err = ensure(ctx); err != nil {
					return nil, err
				}
				var result workflows.DispatchGateProjection
				endpoint, payload, err := dispatcherBoundReadPayload("read-gates", read)
				if err != nil {
					return nil, err
				}
				if read.Session.Purpose == "workflow" {
					err = client.callDispatcherWorkflowRead(ctx, endpoint, payload, &result, read.Session.Intent.Scope)
				} else {
					err = client.Call(ctx, "POST", endpoint, payload, &result)
				}
				return &result, err
			}
			if err != nil {
				return nil, err
			}
			defer close()
			p, err := s.lookupDispatcherBound(ctx, read.Session)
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

// Dedicated enclosing endpoints retain distinct wire types while sharing the
// existing controller admission, verification and one-shot journal.
func dispatcherBoundPayload(operation string, i plugins.DispatchSessionIntent) (string, any, error) {
	if i.Purpose == workflows.IterIdentityCapturePurpose {
		capture, err := i.IdentityCaptureIntent()
		if err != nil {
			return "", nil, err
		}
		endpoint := map[string]string{"inspect-plan": "inspect-identity-capture", "lookup-session": "lookup-identity-capture", "start-session": "start-identity-capture"}[operation]
		if endpoint == "" {
			return "", nil, fmt.Errorf("unsupported identity capture operation")
		}
		return "/dispatcher/" + endpoint, capture, nil
	}

	if i.Purpose != "workflow" {
		return "/dispatcher/" + operation, i, nil
	}
	workflow, err := i.WorkflowIntent()
	if err != nil {
		return "", nil, err
	}
	endpoint := map[string]string{"inspect-plan": "inspect-workflow", "lookup-session": "lookup-workflow", "start-session": "start-workflow"}[operation]
	if endpoint == "" {
		return "", nil, fmt.Errorf("unsupported enclosing operation")
	}
	return "/dispatcher/" + endpoint, workflow, nil
}

func dispatcherBoundReadPayload(operation string, read plugins.DispatchSessionRead) (string, any, error) {
	if read.Session.Purpose == workflows.IterIdentityCapturePurpose {
		capture, err := read.Session.IdentityCaptureIntent()
		if err != nil {
			return "", nil, err
		}
		if operation != "read-identity-capture-result" {
			return "", nil, fmt.Errorf("unsupported identity capture read")
		}
		return "/dispatcher/" + operation, plugins.DispatchIdentityCaptureRead{Capture: capture, RunID: read.RunID}, nil
	}

	if read.Session.Purpose != "workflow" {
		return "/dispatcher/" + operation, read, nil
	}
	workflow, err := read.Session.WorkflowIntent()
	if err != nil {
		return "", nil, err
	}
	if operation == "read-gates" {
		operation = "read-workflow-gates"
	}
	if operation != "read-workflow-gates" && operation != "workflow-status" && operation != "wait-workflow-status" && operation != "read-workflow-result" {
		return "", nil, fmt.Errorf("unsupported enclosing read")
	}
	return "/dispatcher/" + operation, plugins.DispatchWorkflowRead{Workflow: workflow, RunID: read.RunID}, nil
}

func (c *Client) callDispatcherStatusWait(ctx context.Context, endpoint string, input, output any, scope plugins.DispatchScope) error {
	deadline, err := plugins.CaptureDispatcherStatusWaitDeadline(ctx, scope)
	if err != nil {
		return err
	}
	if deadline == nil {
		// The same already validated status payload remains immediately readable
		// without manufacturing a new wait allowance for historical callers.
		return c.Call(ctx, "POST", "/dispatcher/workflow-status", input, output)
	}
	raw, err := json.Marshal(callerDeadlineTransport{Scope: scope, Deadline: deadline})
	if err != nil {
		return err
	}
	return c.Call(context.WithValue(ctx, callerDeadlineTransportKey{}, string(raw)), "POST", endpoint, input, output)
}
