package workflows

import (
	"context"
	"fmt"
	"testing"
)

func TestDispatchCompletionReadsContinuedAndRepairedNativeTask(t *testing.T) {
	for _, repair := range []bool{false, true} {
		t.Run(fmt.Sprint("repair=", repair), func(t *testing.T) {
			calls := 0
			e, store, _ := agentTaskFixture(t, `jobs:
  task:
    steps:
      - id: task
        uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: work
          turns: 4
          output: {format: json, repair-attempts: 1, schema: {type: object, required: [ok], properties: {ok: {type: boolean}}}}
`, func(req SessionRequest) (map[string]any, error) {
				calls++
				if calls == 1 {
					if repair {
						return map[string]any{"text": `{"ok":"invalid"}`}, nil
					}
					return nil, fmt.Errorf("%w: retry fixture", ErrProviderFailure)
				}
				return map[string]any{"text": `{"ok":true}`}, nil
			})
			run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
			if !repair {
				if err == nil {
					t.Fatal("original failure not exercised")
				}
				run, err = e.Resume(context.Background(), run.ID, nil, true)
			}
			if err != nil || run.Status != RunStatusSucceeded {
				t.Fatal(run, err)
			}
			attempts, err := store.Attempts(context.Background(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var selected *Attempt
			for i := range attempts {
				if attempts[i].Status == RunStatusSucceeded && attempts[i].AgentTask != nil {
					selected = &attempts[i]
				}
			}
			if selected == nil {
				t.Fatal("completed attempt missing")
			}
			messages, err := e.Workers.Messages(context.Background(), run.ID, selected.AgentTask.Reference)
			if err != nil {
				t.Fatal(err)
			}
			message, err := completedDispatchMessage(selected.AgentTask.Operation, messages)
			if err != nil || message.RepairOnly != repair {
				t.Fatal(message, err)
			}
			if message.TaskAttemptID != selected.ID && message.TaskAttemptID != selected.TaskAttemptID {
				t.Fatal("result selected a foreign attempt")
			}
			value, err := dispatchStructuredOutput(message, selected.AgentTask)
			if err != nil || !JSONValuesEqual(value, map[string]any{"ok": true}) {
				t.Fatal(value, err)
			}
			if calls != 2 {
				t.Fatal("provider work replayed", calls)
			}
		})
	}
}

func TestDispatchCompletionRejectsUnrelatedSuccessAndUnsafeContinuation(t *testing.T) {
	failed := WorkerMessage{ID: "original", RequestID: "admitted", Status: RunStatusFailed}
	success := WorkerMessage{ID: "other", RequestID: "unrelated", Status: RunStatusSucceeded}
	if _, err := completedDispatchMessage("admitted", []WorkerMessage{failed, success}); err == nil {
		t.Fatal("unrelated success accepted")
	}
	success.RequestID = actionHash([]any{failed.ID, "explicit-session-continuation"})
	failed.UnsafeFailureClass = "cleanup"
	if _, err := completedDispatchMessage("admitted", []WorkerMessage{failed, success}); err == nil {
		t.Fatal("unsafe failure authorized continuation")
	}
	failed.UnsafeFailureClass = ""
	success.Status = RunStatusRunning
	if _, err := completedDispatchMessage("admitted", []WorkerMessage{failed, success}); err == nil {
		t.Fatal("unfinished continuation accepted")
	}
}
