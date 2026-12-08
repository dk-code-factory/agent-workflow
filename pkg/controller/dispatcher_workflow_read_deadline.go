package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
)

// Local retained reads have the same observation allowance as their HTTP
// fallback. Start it before opening either path; an earlier caller end wins.
// This context is used only for reads, never workflow start or execution.
func (c *Client) dispatcherWorkflowReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.HTTP.Timeout > 0 {
		return context.WithTimeout(ctx, c.HTTP.Timeout)
	}
	return context.WithCancel(ctx)
}

// Carry the existing context or HTTP timeout so a remote typed reader can
// discard an advancing observation within the same request allowance.
func (c *Client) callDispatcherWorkflowRead(ctx context.Context, endpoint string, input, output any, scope plugins.DispatchScope) error {
	switch endpoint {
	case "/dispatcher/lookup-workflow", "/dispatcher/workflow-status", "/dispatcher/read-workflow-result", "/dispatcher/read-workflow-gates":
	default:
		return fmt.Errorf("unsupported bounded workflow observation")
	}
	// Historical remote observations also work where a Linux monotonic
	// carrier cannot be represented. Keep their original one-read transport;
	// explicit execution deadline opt-in remains independently unsupported.
	if runtime.GOOS != "linux" {
		return c.Call(ctx, "POST", endpoint, input, output)
	}
	// http.Client applies its timeout inside Do, where it is invisible to the
	// controller's request context. Start that same bound before capturing the
	// carrier; an earlier caller deadline still wins. A client without either
	// bound retains its original single-read behavior.
	ctx, cancel := c.dispatcherWorkflowReadContext(ctx)
	defer cancel()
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
