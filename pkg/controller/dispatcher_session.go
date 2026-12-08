package controller

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// This preparatory comparison proves no result. The workflows reader performs
// the final full family/current/source verification against these exact values.
func (s *Server) dispatcherWorkflowReadExpected(ctx context.Context, i plugins.DispatchSessionIntent) (workflows.DispatchWorkflowReadExpected, error) {
	if err := s.dispatcherSessionWorkspace(i); err != nil {
		return workflows.DispatchWorkflowReadExpected{}, err
	}
	if _, err := i.WorkflowIntent(); err != nil {
		return workflows.DispatchWorkflowReadExpected{}, err
	}
	bound, err := s.Store.DispatchSessionExecution(ctx, i.Provenance().AdmissionRequestID(), i.ExpectedIdentity)
	if err != nil {
		return workflows.DispatchWorkflowReadExpected{}, err
	}
	record := bound.Capture.Record()
	if record.Selection.Envelope == nil {
		return workflows.DispatchWorkflowReadExpected{}, fmt.Errorf("missing enclosing workflow envelope")
	}
	record.Selection.Envelope.BoundaryIdentity = ""
	request := clirunner.PlanAdmissionRequest{NativeRole: record.Selection.NativeRole, SchemaVersion: 1, Config: "agents.yml", WorkspaceClassification: "nonsecret", Workspace: record.Selection.Workspace, Workflow: bound.Entry, Sources: record.Sources, InputsClassification: record.Selection.Classification, Inputs: record.Selection.Inputs, Skills: record.Selection.Skills, Envelope: record.Selection.Envelope}
	if err = plugins.CompareDispatchPureIdentity(i, clirunner.InspectPlan(ctx, request)); err != nil {
		return workflows.DispatchWorkflowReadExpected{}, err
	}
	return workflows.DispatchWorkflowReadExpected{PlanIdentity: i.ExpectedIdentity, Provenance: i.Provenance(), PackageDigest: i.Intent.DerivedDigest, Inputs: i.Intent.Inputs, SecretRefs: i.Intent.SecretRefs, Entry: bound.Entry, SourceIdentity: bound.Capture.Identity(), EngineSHA256: fmt.Sprintf("%x", sha256.Sum256(bound.Engine)), CaptureIdentity: i.CaptureIdentity}, nil
}

func (s *Server) dispatcherSessionWorkspace(i plugins.DispatchSessionIntent) error {
	if err := i.Validate(true); err != nil {
		return err
	}
	if s.Executor == nil || filepath.Clean(s.Executor.WorkspaceDir) != i.Intent.Scope.Workspace {
		return fmt.Errorf("dispatcher session workspace differs")
	}
	return nil
}

func (s *Server) captureDispatcherPlan(ctx context.Context, i plugins.DispatchSessionIntent) (*plugins.DispatchPlanEvidence, *workflows.NativePlanExecution, *workflows.PackageSource, error) {
	bounded, cancel, joinErr := s.identityCaptureContext(ctx, i)
	if joinErr != nil {
		return nil, nil, nil, joinErr
	}
	defer cancel()
	ctx = bounded
	if s.Executor == nil || filepath.Clean(s.Executor.WorkspaceDir) != i.Intent.Scope.Workspace {
		return nil, nil, nil, fmt.Errorf("dispatcher plan workspace differs")
	}
	if _, err := s.prepareDispatcher(i.Intent); err != nil {
		return nil, nil, nil, err
	}
	request, source, err := plugins.CaptureDispatchPlan(ctx, i)
	if err != nil {
		return nil, nil, nil, err
	}
	if i.ExpectedPureIdentity != "" {
		if err := plugins.CompareDispatchPureIdentity(i, clirunner.InspectPlan(ctx, request)); err != nil {
			return nil, nil, nil, err
		}
	}
	if s.Executor.Boundary != nil {
		boundary, ok := s.Executor.Boundary.(interface{ NativePlanBoundaryIdentity() string })
		if !ok || boundary.NativePlanBoundaryIdentity() == "" {
			return nil, nil, nil, fmt.Errorf("controller boundary lacks captured execution identity")
		}
		request.Envelope.BoundaryIdentity = boundary.NativePlanBoundaryIdentity()
	}
	inspector, ok := s.Executor.Agents.(interface {
		InspectPlanRuntime(context.Context, clirunner.PlanAdmissionRequest) clirunner.PlanAdmissionReport
	})
	if !ok {
		return nil, nil, nil, fmt.Errorf("controller does not support exact captured runtime inspection")
	}
	runtimeReport := inspector.InspectPlanRuntime(ctx, request)
	if runtimeReport.SelectionBinding != "actual-configured-runner" {
		return nil, nil, nil, fmt.Errorf("configured dispatcher runtime selection differs from capture")
	}
	report := clirunner.InspectPlan(ctx, request)
	report.SelectionBinding = runtimeReport.SelectionBinding
	report.SelectedRole = runtimeReport.SelectedRole
	report.SelectedRuntime = runtimeReport.SelectedRuntime
	evidence := plugins.DispatchPlanProjection(report)
	if !report.Bound {
		return &evidence, nil, nil, nil
	}
	expected := i.ExpectedIdentity
	if expected == "" {
		expected = report.Identity
	}
	bound, err := clirunner.BindNativePlan(ctx, request, expected)
	if err != nil {
		return nil, nil, nil, err
	}
	if i.Purpose == workflows.IterIdentityCapturePurpose {
		if err = bound.Capture.CheckIdentityCapture(ctx, bound.Entry); err != nil {
			return nil, nil, nil, err
		}
	}
	engine, ok := s.Executor.Agents.(workflows.NativePlanEngine)
	if !ok {
		return nil, nil, nil, fmt.Errorf("controller does not support captured native sessions")
	}
	if _, _, _, err = engine.NativePlanControls(ctx, bound.Capture, bound.Engine); err != nil {
		return nil, nil, nil, err
	}
	return &evidence, bound, source, nil
}

// InspectDispatcherPlan compares the actual controller engine with independently
// captured package/configuration bytes. No provider preflight or session starts.
func (s *Server) InspectDispatcherPlan(ctx context.Context, i plugins.DispatchSessionIntent) (*plugins.DispatchPlanEvidence, error) {
	if i.Purpose == "workflow" || i.Purpose == workflows.IterIdentityCapturePurpose {
		return nil, fmt.Errorf("enclosing workflow requires its typed operation")
	}
	evidence, _, _, err := s.captureDispatcherPlan(ctx, i)
	return evidence, err
}

func (s *Server) LookupDispatcherSession(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
	if i.Purpose == "workflow" || i.Purpose == workflows.IterIdentityCapturePurpose {
		return nil, fmt.Errorf("enclosing workflow requires its typed operation")
	}
	return s.lookupDispatcherBound(ctx, i)
}

func (s *Server) lookupDispatcherBound(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
	if i.Purpose == "workflow" {
		expected, err := s.dispatcherWorkflowReadExpected(ctx, i)
		if err != nil {
			return nil, err
		}
		return s.Executor.LookupDispatcherWorkflow(ctx, expected)
	}
	if err := s.dispatcherSessionWorkspace(i); err != nil {
		return nil, err
	}
	p, err := s.Store.DispatchRequest(ctx, i.Provenance().AdmissionRequestID())
	if err != nil {
		return nil, err
	}
	run, snap, err := s.Store.Load(ctx, p.RunID)
	if err != nil {
		return nil, err
	}
	if p.Provenance != i.Provenance() || p.Package.Digest != i.Intent.DerivedDigest || run.NativePlanSHA != i.ExpectedIdentity || snap.NativePlan == nil || snap.NativePlan.SHA256 != i.ExpectedIdentity || !workflows.JSONValuesEqual(snap.Inputs, i.Intent.Inputs) || !workflows.JSONValuesEqual(snap.SecretRefs, i.Intent.SecretRefs) {
		return nil, fmt.Errorf("dispatcher correlation reused with different bound content")
	}
	if i.CaptureIdentity != "" {
		budget, joinErr := s.Store.DispatcherIdentityCaptureDeadline(ctx, i.Provenance(), i.CaptureIdentity)
		if joinErr != nil {
			return nil, joinErr
		}
		if !workflows.JSONValuesEqual(snap.CallerDeadline, budget) {
			return nil, fmt.Errorf("retained workflow capture deadline differs")
		}
	}
	if i.Purpose == "workflow" || i.Purpose == workflows.IterIdentityCapturePurpose {
		// Compare the original pure identity from owned captured bytes, without
		// consulting current configuration or the removed installation on recovery.
		bound, err := s.Store.DispatchSessionExecution(ctx, i.Provenance().AdmissionRequestID(), i.ExpectedIdentity)
		if err != nil {
			return nil, err
		}
		record := bound.Capture.Record()
		if record.Selection.Envelope == nil {
			return nil, fmt.Errorf("missing enclosing workflow envelope")
		}
		record.Selection.Envelope.BoundaryIdentity = ""
		request := clirunner.PlanAdmissionRequest{NativeRole: record.Selection.NativeRole, SchemaVersion: 1, Config: "agents.yml", WorkspaceClassification: "nonsecret", Workspace: record.Selection.Workspace, Workflow: bound.Entry, Sources: record.Sources, InputsClassification: record.Selection.Classification, Inputs: record.Selection.Inputs, Skills: record.Selection.Skills, Envelope: record.Selection.Envelope}
		if err := plugins.CompareDispatchPureIdentity(i, clirunner.InspectPlan(ctx, request)); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// StartDispatcherSession performs capture and comparison before deduplication,
// then records a one-shot admission decision before any execution preparation.
func (s *Server) StartDispatcherSession(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
	if i.Purpose == "workflow" || i.Purpose == workflows.IterIdentityCapturePurpose {
		return nil, fmt.Errorf("enclosing workflow requires its typed operation")
	}
	return s.startDispatcherBound(ctx, i)
}

func (s *Server) startDispatcherBound(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
	if err := s.dispatcherSessionWorkspace(i); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.RecoveryOnly {
		return nil, fmt.Errorf("recovery controller cannot admit fresh sessions")
	}
	bounded, cancel, joinErr := s.identityCaptureContext(ctx, i)
	if joinErr != nil {
		return nil, joinErr
	}
	defer cancel()
	ctx = bounded
	_, bound, source, err := s.captureDispatcherPlan(ctx, i)
	if err != nil {
		return nil, err
	}
	if bound == nil {
		return nil, fmt.Errorf("dispatcher plan is not bound")
	}
	existing, err := s.lookupDispatcherBound(ctx, i)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err = s.requireReady(ctx); err != nil {
		return nil, err
	}
	queued, err := s.Store.QueueDepth(ctx)
	if err != nil {
		return nil, err
	}
	if queued >= s.MaxQueued {
		return nil, fmt.Errorf("queued run limit reached")
	}
	if err = plugins.ReserveDispatchSessionStart(s.Dir, "admission", i); err != nil {
		return nil, err
	}
	secrets, err := ResolveSecrets(i.Intent.SecretRefs)
	if err != nil {
		return nil, err
	}
	if err = s.recheckIdentityCaptureJoin(ctx, i); err != nil {
		return nil, err
	}
	run, err := s.Executor.Prepare(ctx, workflows.RunRequest{NativePlan: bound, Package: source, Ref: source.Binding.Workflow, RequestID: i.Provenance().AdmissionRequestID(), Inputs: i.Intent.Inputs, SecretRefs: i.Intent.SecretRefs, Secrets: secrets})
	if err != nil {
		return nil, fmt.Errorf("prepare bound dispatcher session: %w", err)
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	p, err := s.Store.DispatchRun(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("read admitted dispatcher session: %w", err)
	}
	return p, nil
}

func (s *Server) dispatcherSessionAPI(w http.ResponseWriter, r *http.Request) bool {
	if s.dispatcherIdentityCaptureAPI(w, r) {
		return true
	}
	if !strings.HasPrefix(r.URL.Path, "/dispatcher/") {
		return false
	}
	fail := func(err error) {
		w.WriteHeader(409)
		message := err.Error()
		// Pure inspection and retained reads must not consult credentials just
		// to produce diagnostics. Fresh admission already uses ordinary engine
		// secret resolution and redaction at its execution boundary.
		if r.URL.Path == "/dispatcher/start-session" || r.URL.Path == "/dispatcher/start-workflow" {
			message = workflows.Redact(message, dispatcherSecrets(s))
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	if r.Method != "POST" {
		fail(fmt.Errorf("unsupported dispatcher method"))
		return true
	}
	var session plugins.DispatchSessionIntent
	var read plugins.DispatchSessionRead
	var workflow plugins.DispatchWorkflowIntent
	var workflowRead plugins.DispatchWorkflowRead
	operation := r.URL.Path
	enclosing := false
	switch operation {
	case "/dispatcher/inspect-workflow", "/dispatcher/start-workflow", "/dispatcher/lookup-workflow", "/dispatcher/workflow-status", "/dispatcher/wait-workflow-status", "/dispatcher/read-workflow-gates", "/dispatcher/read-workflow-result":
		enclosing = true
	}
	var target any = &session
	if r.URL.Path == "/dispatcher/session-result" || r.URL.Path == "/dispatcher/read-gates" {
		target = &read
	}
	if enclosing {
		target = &workflow
		if operation == "/dispatcher/workflow-status" || operation == "/dispatcher/wait-workflow-status" || operation == "/dispatcher/read-workflow-gates" || operation == "/dispatcher/read-workflow-result" {
			target = &workflowRead
		}
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		fail(err)
		return true
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		fail(fmt.Errorf("expected one dispatcher request"))
		return true
	}
	var result any
	var err error
	if enclosing {
		if operation == "/dispatcher/workflow-status" || operation == "/dispatcher/wait-workflow-status" || operation == "/dispatcher/read-workflow-gates" || operation == "/dispatcher/read-workflow-result" {
			workflow = workflowRead.Workflow
			read = plugins.DispatchSessionRead{Session: workflow.BoundIntent(), RunID: workflowRead.RunID}
		}
		session = workflow.BoundIntent()
		if session.ExpectedPureIdentity == "" {
			fail(fmt.Errorf("enclosing workflow requires exact pure plan identity"))
			return true
		}
	} else if session.Purpose == "workflow" || read.Session.Purpose == "workflow" || session.Purpose == workflows.IterIdentityCapturePurpose || read.Session.Purpose == workflows.IterIdentityCapturePurpose {
		fail(fmt.Errorf("enclosing workflow requires its typed operation"))
		return true
	}
	switch operation {
	case "/dispatcher/inspect-plan", "/dispatcher/inspect-workflow":
		result, _, _, err = s.captureDispatcherPlan(r.Context(), session)
	case "/dispatcher/start-session", "/dispatcher/start-workflow":
		var bounded context.Context
		var cancel context.CancelFunc
		bounded, cancel, err = originalCallerContext(r, session.Intent.Scope)
		if err == nil {
			defer cancel()
			result, err = s.startDispatcherBound(bounded, session)
		}
	case "/dispatcher/lookup-session", "/dispatcher/lookup-workflow":
		lookupContext := r.Context()
		if operation == "/dispatcher/lookup-workflow" {
			bounded, cancel, budgetErr := originalCallerContext(r, session.Intent.Scope)
			if budgetErr != nil {
				err = budgetErr
				break
			}
			defer cancel()
			lookupContext = bounded
		}
		p, e := s.lookupDispatcherBound(lookupContext, session)
		if errors.Is(e, sql.ErrNoRows) {
			e = nil
		}
		result = struct {
			Found    bool                          `json:"found"`
			Retained *workflows.DispatchProjection `json:"retained,omitempty"`
		}{p != nil, p}
		err = e
	case "/dispatcher/session-result", "/dispatcher/read-gates", "/dispatcher/workflow-status", "/dispatcher/wait-workflow-status", "/dispatcher/read-workflow-gates", "/dispatcher/read-workflow-result":
		session = read.Session
		if err = s.dispatcherSessionWorkspace(session); err != nil {
			break
		}
		if len(read.RunID) != 32 || strings.Trim(read.RunID, "0123456789abcdef") != "" {
			err = fmt.Errorf("invalid dispatcher run identity")
			break
		}
		readContext := r.Context()
		if operation == "/dispatcher/workflow-status" || operation == "/dispatcher/wait-workflow-status" || operation == "/dispatcher/read-workflow-result" || operation == "/dispatcher/read-workflow-gates" {
			if operation == "/dispatcher/wait-workflow-status" && len(r.Header.Values(callerDeadlineHeader)) != 1 {
				err = fmt.Errorf("workflow wait requires original caller deadline")
				break
			}
			bounded, cancel, budgetErr := originalCallerContext(r, session.Intent.Scope)
			if budgetErr != nil {
				err = budgetErr
				break
			}
			defer cancel()
			readContext = bounded
			if operation == "/dispatcher/wait-workflow-status" {
				if err = bindWorkflowWaitWriteDeadline(w, readContext); err != nil {
					break
				}
			}
		}
		if operation == "/dispatcher/workflow-status" || operation == "/dispatcher/wait-workflow-status" || operation == "/dispatcher/read-workflow-result" {
			expected, e := s.dispatcherWorkflowReadExpected(readContext, session)
			if e != nil {
				err = e
				break
			}
			switch operation {
			case "/dispatcher/workflow-status":
				result, err = s.Executor.ReadDispatcherWorkflowStatus(readContext, read.RunID, expected)
			case "/dispatcher/wait-workflow-status":
				result, err = s.Executor.WaitDispatcherWorkflowRead(readContext, read.RunID, expected)
			case "/dispatcher/read-workflow-result":
				result, err = s.Executor.ReadDispatcherWorkflowResult(readContext, read.RunID, expected)
			}
			break
		}
		p, e := s.lookupDispatcherBound(readContext, session)
		if e != nil {
			err = e
			break
		}
		if p.RunID != read.RunID {
			err = fmt.Errorf("dispatcher run binding differs")
			break
		}
		if operation == "/dispatcher/wait-workflow-status" {
			result, err = s.Executor.WaitDispatcherWorkflowStatus(readContext, read.RunID, session.ExpectedIdentity, session.Provenance())
		} else if operation == "/dispatcher/workflow-status" {
			result, err = s.Store.DispatchWorkflowStatus(r.Context(), read.RunID, session.ExpectedIdentity, session.Provenance())
		} else if operation == "/dispatcher/read-workflow-result" {
			result, err = s.Store.DispatchWorkflowResult(r.Context(), read.RunID, session.ExpectedIdentity, session.Provenance())
		} else if operation == "/dispatcher/session-result" {
			result, err = s.Store.DispatchSessionResult(r.Context(), read.RunID, session.ExpectedIdentity, session.Provenance())
		} else {
			gateContext := r.Context()
			if operation == "/dispatcher/read-workflow-gates" {
				gateContext = readContext
			}
			gates, e := s.Store.DispatchSessionGates(gateContext, read.RunID, session.ExpectedIdentity, session.Provenance())
			err = e
			result = &workflows.DispatchGateProjection{Version: 1, Session: p, PlanIdentity: session.ExpectedIdentity, Gates: gates}
		}
	default:
		err = fmt.Errorf("unsupported dispatcher operation")
	}
	if err != nil {
		fail(err)
	} else {
		_ = json.NewEncoder(w).Encode(result)
	}
	return true
}

func dispatcherSecrets(s *Server) map[string]string {
	if s.Executor != nil {
		if source, ok := s.Executor.Agents.(interface{ SecretValues() map[string]string }); ok {
			return source.SecretValues()
		}
	}
	return nil
}
