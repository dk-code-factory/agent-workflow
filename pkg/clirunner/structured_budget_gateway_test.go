package clirunner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Exercise the pinned CLI's actual formatting counter after ordinary tool
// results. Its limit counts StructuredOutput calls, rather than repair calls.
func TestSDKNativeAgainstFakeGatewayStructuredBudget(t *testing.T) {
	if os.Getenv("AGENT_WORKFLOW_SDK_TEST") != "1" {
		t.Skip("requires locked SDK dependencies; loopback fake API only")
	}
	for _, policy := range []string{"workspace-role", "read-only-task"} {
		for _, outcome := range []string{"valid", "invalid", "missing"} {
			t.Run(policy+"/"+outcome, func(t *testing.T) {
				root := t.TempDir()
				proposal := filepath.Join(root, "proposal.txt")
				const marker = "STRUCTURED_BUDGET_PROPOSAL"
				if err := os.WriteFile(proposal, []byte(marker), 0600); err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !strings.HasSuffix(r.URL.Path, "/messages") {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"data":[],"has_more":false,"input_tokens":16}`))
						return
					}
					var payload map[string]any
					if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					stage := calls.Add(1)
					seen := map[string]bool{}
					tools, _ := payload["tools"].([]any)
					for _, value := range tools {
						tool, _ := value.(map[string]any)
						name, _ := tool["name"].(string)
						seen[name] = true
					}
					if !reflect.DeepEqual(seen, map[string]bool{"Glob": true, "Read": true, "StructuredOutput": true}) {
						t.Errorf("unexpected native formatting grant: %v", seen)
					}
					model, _ := payload["model"].(string)
					writer := skillChildSDKWriter{ResponseWriter: w, id: fmt.Sprintf("msg_structured_budget_%d", stage)}
					checkToolResult := func(id, marker string) {
						messages, _ := payload["messages"].([]any)
						for _, raw := range messages {
							message, _ := raw.(map[string]any)
							blocks, _ := message["content"].([]any)
							for _, raw := range blocks {
								block, _ := raw.(map[string]any)
								if block["type"] == "tool_result" && block["tool_use_id"] == id {
									content, _ := json.Marshal(block["content"])
									if block["is_error"] == true || !strings.Contains(string(content), marker) {
										t.Errorf("native %s did not return the expected inspection result: %s", id, content)
									}
									return
								}
							}
						}
						t.Errorf("native inspection tool result %s missing", id)
					}
					switch stage {
					case 1:
						writeSDKMessage(writer, model, []map[string]any{{"type": "tool_use", "id": "inspect-glob", "name": "Glob", "input": map[string]any{"pattern": "proposal.txt", "path": root}}}, "tool_use")
					case 2:
						checkToolResult("inspect-glob", "proposal.txt")
						writeSDKMessage(writer, model, []map[string]any{{"type": "tool_use", "id": "inspect-read", "name": "Read", "input": map[string]any{"file_path": proposal}}}, "tool_use")
					case 3:
						checkToolResult("inspect-read", marker)
						if outcome == "missing" {
							writeSDKMessage(writer, model, []map[string]any{{"type": "text", "text": "NATIVE_PLAIN_VERDICT"}}, "end_turn")
							return
						}
						var approved any = true
						if outcome == "invalid" {
							approved = "invalid boolean"
						}
						writeSDKMessage(writer, model, []map[string]any{{"type": "tool_use", "id": "format-verdict", "name": "StructuredOutput", "input": map[string]any{"approved": approved}}}, "tool_use")
					default:
						t.Error("native formatter made an unadmitted second attempt")
						writeSDKMessage(writer, model, []map[string]any{{"type": "text", "text": "UNEXPECTED_RETRY"}}, "end_turn")
					}
				}))
				defer gateway.Close()
				bridge, err := filepath.Abs("../../bridge/claude/bridge.mjs")
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("STRUCTURED_BUDGET_KEY", "fake-loopback-key-only")
				runner := &Runner{Workspace: root, Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": {Provider: "claude-sdk", Bridge: bridge, Model: "claude-sonnet-4-6", Tools: []string{"Read", "Glob"}, Authentication: Authentication{Mode: "gateway", Endpoint: gateway.URL, CredentialEnv: "STRUCTURED_BUDGET_KEY"}}}}}
				request := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{AgentID: "native", ParentWorkerID: "agent-budget", InvocationID: "original-budget", Prompt: "Inspect the proposal and return a verdict.", Output: &workflows.AgentOutputContract{Format: "json", RepairAttempts: 0, Schema: map[string]any{"type": "object", "required": []string{"approved"}, "additionalProperties": false, "properties": map[string]any{"approved": map[string]any{"type": "boolean"}}}}}}
				if policy == "read-only-task" {
					request.Definition, err = runner.AdmitNativeTask(&workflows.AgentDefinition{Name: "validator", ToolPolicy: "read-only"})
					if err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				result, err := runner.RunTurn(ctx, request, nil)
				if calls.Load() != 3 {
					t.Fatalf("inspection and single formatting attempt used %d API calls; result=%+v err=%v", calls.Load(), result, err)
				}
				usage, _ := result.Outputs["usage"].(map[string]any)
				if fmt.Sprint(usage["input_tokens"]) != "48" || fmt.Sprint(usage["output_tokens"]) != "15" {
					t.Fatal("original inspection and formatting usage was lost", usage)
				}
				if outcome == "invalid" {
					if err == nil || !strings.Contains(err.Error(), "Failed to provide valid structured output after 1 attempts") || result.Status != workflows.RunStatusFailed || result.Outputs["structured"] != nil {
						t.Fatalf("invalid native formatter did not exhaust its original attempt: %+v err=%v", result, err)
					}
					return
				}
				if outcome == "missing" {
					if err != nil || result.Outputs["text"] != "NATIVE_PLAIN_VERDICT" || result.Outputs["structured"] != nil || workflows.ValidateAgentStructuredOutput(fmt.Sprint(result.Outputs["text"]), request.Output).Valid {
						t.Fatalf("missing formatter did not return its original answer for engine validation: %+v err=%v", result, err)
					}
					return
				}
				if err != nil || result.Status != workflows.RunStatusSucceeded || result.Outputs["text"] != `{"approved":true}` {
					t.Fatalf("inspection prevented original formatting result: %+v err=%v", result, err)
				}
				if policy == "read-only-task" && (result.TaskPolicy == nil || !result.TaskPolicy.FormattingTool) {
					t.Fatal("read-only formatting grant missing", result.TaskPolicy)
				}
			})
		}
	}
}
