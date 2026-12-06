package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func (s *Server) dispatcherIdentityCaptureAPI(w http.ResponseWriter, r *http.Request) bool {
	operation := r.URL.Path
	switch operation {
	case "/dispatcher/inspect-identity-capture", "/dispatcher/start-identity-capture", "/dispatcher/lookup-identity-capture", "/dispatcher/read-identity-capture-result":
	default:
		return false
	}
	fail := func(err error) {
		w.WriteHeader(http.StatusConflict)
		message := err.Error()
		if operation == "/dispatcher/start-identity-capture" {
			message = workflows.Redact(message, dispatcherSecrets(s))
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	if r.Method != "POST" {
		fail(fmt.Errorf("unsupported identity capture method"))
		return true
	}
	var capture plugins.DispatchIdentityCaptureIntent
	var read plugins.DispatchIdentityCaptureRead
	var target any = &capture
	if operation == "/dispatcher/read-identity-capture-result" {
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
		fail(fmt.Errorf("expected one identity capture request"))
		return true
	}
	if operation == "/dispatcher/read-identity-capture-result" {
		capture = read.Capture
	}
	i := capture.BoundIntent()
	var result any
	var err error
	switch operation {
	case "/dispatcher/inspect-identity-capture":
		result, _, _, err = s.captureDispatcherPlan(r.Context(), i)
	case "/dispatcher/lookup-identity-capture":
		var projection *workflows.DispatchProjection
		projection, err = s.lookupDispatcherBound(r.Context(), i)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		result = struct {
			Found    bool                          `json:"found"`
			Retained *workflows.DispatchProjection `json:"retained,omitempty"`
		}{projection != nil, projection}
	case "/dispatcher/start-identity-capture":
		// This new opt-in entry never falls back to a fresh controller timeout.
		if len(r.Header.Values(callerDeadlineHeader)) != 1 {
			err = fmt.Errorf("identity capture requires original caller deadline")
			break
		}
		ctx, cancel, boundErr := originalCallerContext(r, i.Intent.Scope)
		if boundErr != nil {
			err = boundErr
			break
		}
		defer cancel()
		result, err = s.startDispatcherBound(ctx, i)
	case "/dispatcher/read-identity-capture-result":
		var projection *workflows.DispatchProjection
		projection, err = s.lookupDispatcherBound(r.Context(), i)
		if err != nil {
			break
		}
		if projection.RunID != read.RunID {
			err = fmt.Errorf("identity capture run differs")
			break
		}
		result, err = s.Store.DispatchIdentityCaptureResult(r.Context(), read.RunID, i.ExpectedIdentity, i.Provenance())
	}
	if err != nil {
		fail(err)
	} else {
		_ = json.NewEncoder(w).Encode(result)
	}
	return true
}

// The verified budget is private to one typed request. Configured inspection
// shares its enclosing start's clip; the admission path reads the capture again
// immediately before preparation. No later request can obtain this context.
type identityCaptureJoinKey struct{}
type identityCaptureJoin struct {
	scope    plugins.DispatchScope
	identity string
	deadline *workflows.CallerDeadline
}

func (s *Server) identityCaptureContext(ctx context.Context, i plugins.DispatchSessionIntent) (context.Context, context.CancelFunc, error) {
	if i.CaptureIdentity == "" {
		return ctx, func() {}, nil
	}
	if owned, ok := ctx.Value(identityCaptureJoinKey{}).(identityCaptureJoin); ok && owned.scope == i.Intent.Scope && owned.identity == i.CaptureIdentity {
		return ctx, func() {}, ctx.Err()
	}
	budget, err := s.Store.DispatcherIdentityCaptureDeadline(ctx, i.Provenance(), i.CaptureIdentity)
	if err != nil {
		return nil, nil, err
	}
	bounded, cancel, err := workflows.WithOriginalCallerDeadline(ctx, budget)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(bounded, identityCaptureJoinKey{}, identityCaptureJoin{i.Intent.Scope, i.CaptureIdentity, budget}), cancel, nil
}
func (s *Server) recheckIdentityCaptureJoin(ctx context.Context, i plugins.DispatchSessionIntent) error {
	if i.CaptureIdentity == "" {
		return ctx.Err()
	}
	owned, ok := ctx.Value(identityCaptureJoinKey{}).(identityCaptureJoin)
	if !ok || owned.scope != i.Intent.Scope || owned.identity != i.CaptureIdentity {
		return fmt.Errorf("identity capture join not owned by current admission")
	}
	budget, err := s.Store.DispatcherIdentityCaptureDeadline(ctx, i.Provenance(), i.CaptureIdentity)
	if err != nil {
		return err
	}
	if !workflows.JSONValuesEqual(owned.deadline, budget) {
		return fmt.Errorf("identity capture changed during admission")
	}
	return ctx.Err()
}
