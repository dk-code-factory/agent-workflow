package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

const callerDeadlineHeader = "Agent-Workflow-Original-Caller-Deadline"

type callerDeadlineTransport struct {
	Scope    plugins.DispatchScope     `json:"scope"`
	Deadline *workflows.CallerDeadline `json:"deadline"`
}
type callerDeadlineTransportKey struct{}

// CallDispatcher carries control captured from the engine-owned caller context,
// separately from host intent JSON. The existing private Unix socket supplies
// local owner authentication; admission independently recaptures the exact scope.
func (c *Client) CallDispatcher(ctx context.Context, method, path string, input, output any, scope plugins.DispatchScope) error {
	d, err := plugins.CaptureDispatcherCallerDeadline(ctx, scope)
	if err != nil {
		return err
	}
	if d != nil {
		raw, err := json.Marshal(callerDeadlineTransport{Scope: scope, Deadline: d})
		if err != nil {
			return err
		}
		ctx = context.WithValue(ctx, callerDeadlineTransportKey{}, string(raw))
	}
	return c.Call(ctx, method, path, input, output)
}

func originalCallerContext(r *http.Request, scope plugins.DispatchScope) (context.Context, context.CancelFunc, error) {
	values := r.Header.Values(callerDeadlineHeader)
	if len(values) == 0 {
		return r.Context(), func() {}, nil
	}
	if len(values) != 1 || len(values[0]) > 4096 {
		return nil, nil, fmt.Errorf("invalid original caller deadline transport")
	}
	var control callerDeadlineTransport
	decoder := json.NewDecoder(strings.NewReader(values[0]))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&control); err != nil {
		return nil, nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, nil, fmt.Errorf("expected one original caller deadline")
	}
	if err := scope.Validate(); err != nil {
		return nil, nil, err
	}
	if control.Scope != scope || control.Deadline == nil {
		return nil, nil, fmt.Errorf("original caller deadline scope differs")
	}
	return workflows.WithOriginalCallerDeadline(r.Context(), control.Deadline)
}
