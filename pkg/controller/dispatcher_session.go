package controller

import (
	"context"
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
	evidence, _, _, err := s.captureDispatcherPlan(ctx, i)
	return evidence, err
}

func (s *Server) LookupDispatcherSession(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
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
	return p, nil
}

// StartDispatcherSession performs capture and comparison before deduplication,
// then records a one-shot admission decision before any execution preparation.
func (s *Server) StartDispatcherSession(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
	if err := s.dispatcherSessionWorkspace(i); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.RecoveryOnly {
		return nil, fmt.Errorf("recovery controller cannot admit fresh sessions")
	}
	_, bound, source, err := s.captureDispatcherPlan(ctx, i)
	if err != nil {
		return nil, err
	}
	if bound == nil {
		return nil, fmt.Errorf("dispatcher plan is not bound")
	}
	existing, err := s.LookupDispatcherSession(ctx, i)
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
	if !strings.HasPrefix(r.URL.Path, "/dispatcher/") {
		return false
	}
	fail := func(err error) {
		w.WriteHeader(409)
		message := err.Error()
		// Pure inspection and retained reads must not consult credentials just
		// to produce diagnostics. Fresh admission already uses ordinary engine
		// secret resolution and redaction at its execution boundary.
		if r.URL.Path == "/dispatcher/start-session" {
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
	var target any = &session
	if r.URL.Path == "/dispatcher/session-result" || r.URL.Path == "/dispatcher/read-gates" {
		target = &read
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
	switch r.URL.Path {
	case "/dispatcher/inspect-plan":
		result, err = s.InspectDispatcherPlan(r.Context(), session)
	case "/dispatcher/start-session":
		result, err = s.StartDispatcherSession(r.Context(), session)
	case "/dispatcher/lookup-session":
		p, e := s.LookupDispatcherSession(r.Context(), session)
		if errors.Is(e, sql.ErrNoRows) {
			e = nil
		}
		result = struct {
			Found    bool                          `json:"found"`
			Retained *workflows.DispatchProjection `json:"retained,omitempty"`
		}{p != nil, p}
		err = e
	case "/dispatcher/session-result", "/dispatcher/read-gates":
		session = read.Session
		if err = s.dispatcherSessionWorkspace(session); err != nil {
			break
		}
		if len(read.RunID) != 32 || strings.Trim(read.RunID, "0123456789abcdef") != "" {
			err = fmt.Errorf("invalid dispatcher run identity")
			break
		}
		p, e := s.LookupDispatcherSession(r.Context(), session)
		if e != nil {
			err = e
			break
		}
		if p.RunID != read.RunID {
			err = fmt.Errorf("dispatcher run binding differs")
			break
		}
		if r.URL.Path == "/dispatcher/session-result" {
			result, err = s.Store.DispatchSessionResult(r.Context(), read.RunID, session.ExpectedIdentity, session.Provenance())
		} else {
			gates, e := s.Store.DispatchSessionGates(r.Context(), read.RunID, session.ExpectedIdentity, session.Provenance())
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
