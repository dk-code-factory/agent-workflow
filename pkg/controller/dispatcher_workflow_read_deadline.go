package controller

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
)

// Carry only an existing observation end so a remote typed reader has the
// same bounded retry context as a local reader. Never invent a read allowance.
func (c *Client) callDispatcherWorkflowRead(ctx context.Context, endpoint string, input, output any, scope plugins.DispatchScope) error {
	switch endpoint {
	case "/dispatcher/lookup-workflow", "/dispatcher/workflow-status", "/dispatcher/read-workflow-result":
	default:
		return fmt.Errorf("unsupported bounded workflow observation")
	}
	deadline, err := plugins.CaptureDispatcherStatusWaitDeadline(ctx, scope)
	if err != nil {
		return err
	}
	if deadline == nil {
		return c.Call(ctx, "POST", endpoint, input, output)
	}
	raw, err := json.Marshal(callerDeadlineTransport{Scope: scope, Deadline: deadline})
	if err != nil {
		return err
	}
	return c.Call(context.WithValue(ctx, callerDeadlineTransportKey{}, string(raw)), "POST", endpoint, input, output)
}
