package clirunner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestSDKOriginalExactNumberRejectsRoundedCallback(t *testing.T) {
	for _, callbackFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "proof-first", true: "callback-first"}[callbackFirst], func(t *testing.T) {
			definition := workflows.ToolDefinition{Server: "fixture", Name: "lookup"}
			binding := &sdkBoundaryBinding{definition: definition}
			batch := newSDKBrokerBatch(&workflows.InvocationTools{Binding: binding}, nil, nil)
			data := map[string]any{"response_id": "response", "model": "fixture", "stop_reason": "tool_use", "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}, "calls": []map[string]any{{"id": "call", "name": "mcp__broker__" + workflows.ToolWireName(definition), "arguments": json.RawMessage(`{"id":9007199254740993}`)}}}
			if err := batch.start(data); err != nil {
				t.Fatal(err)
			}
			callback := workflows.ToolRequest{CallID: "call", Server: definition.Server, Tool: definition.Name, Arguments: json.RawMessage(`{"id":9007199254740992}`)}
			var err error
			if callbackFirst {
				if err = batch.queue(callback); err != nil {
					t.Fatal(err)
				}
				err = batch.seal(context.Background(), data, "fixture", "session")
			} else {
				if err = batch.seal(context.Background(), data, "fixture", "session"); err != nil {
					t.Fatal(err)
				}
				err = batch.queue(callback)
			}
			if err == nil || !strings.Contains(err.Error(), "callback") {
				t.Fatalf("rounded callback was not rejected: %v", err)
			}
			if binding.calls.Load() != 0 {
				t.Fatal("rounded identifier reached broker effects")
			}
		})
	}
}
