package workflows

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

type namedRedactionString string
type redactionMarshaler int

func (redactionMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(`{"credential":"private-typed-output"}`), nil
}

func TestRedactionProtectsTypedJSONContainers(t *testing.T) {
	const secret = "private-typed-output"
	original := map[string]any{
		"slice": []string{secret}, "map": map[string]string{secret: secret}, "array": [1]string{secret},
		"nested": []map[string][]string{{"messages": {secret}}}, "named": namedRedactionString(secret),
		"struct": &struct {
			Messages []string `json:"messages"`
			Exact    uint64   `json:"exact"`
		}{[]string{secret}, 9007199254740993},
		"raw": json.RawMessage(`{"value":"private-typed-output"}`), "custom": redactionMarshaler(1), "nil": ([]string)(nil),
	}
	before, _ := json.Marshal(original)
	safe := RedactValue(original, map[string]string{"token": secret})
	encoded, err := json.Marshal(safe)
	if err != nil || strings.Contains(string(encoded), secret) || !strings.Contains(string(encoded), "9007199254740993") {
		t.Fatal("typed JSON value escaped redaction or lost precision", string(encoded), err)
	}
	after, _ := json.Marshal(original)
	if string(before) != string(after) {
		t.Fatal("redaction mutated typed output")
	}
	var shape map[string]any
	if err = json.Unmarshal(encoded, &shape); err != nil {
		t.Fatal(err)
	}
	if shape["nil"] != nil || !reflect.DeepEqual(shape["slice"], []any{"[REDACTED]"}) {
		t.Fatal(shape)
	}
}

type collidingSecretRunner struct{ AgentRunner }

func (collidingSecretRunner) SecretValues() map[string]string {
	return map[string]string{"OPENAI_API_KEY": "provider-collision-token"}
}

func TestWorkflowSecretCollisionIsRedactedInResultAndJournal(t *testing.T) {
	const secret = "workflow-collision-token"
	runner := collidingSecretRunner{agentFunc(func(context.Context, AgentRequest) (map[string]any, error) {
		return map[string]any{"text": []string{secret, "provider-collision-token"}}, nil
	})}
	e, store := durableExecutor(t, "jobs: {x: {steps: [{uses: agent/run, with: {prompt: hi, agent: a.yaml}}]}}\n", runner)
	run, err := e.Run(t.Context(), RunRequest{Ref: "workflows/main.yml", Secrets: map[string]string{"OPENAI_API_KEY": secret}})
	if err != nil {
		t.Fatal(err)
	}
	saved, _, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := store.Attempts(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{run, saved, attempts} {
		raw, err := json.Marshal(value)
		if err != nil || strings.Contains(string(raw), secret) || strings.Contains(string(raw), "provider-collision-token") {
			t.Fatal("colliding credential leaked", string(raw), err)
		}
	}
}

func TestRedactionValueUnionNeverUsesSourceKeyPrecedence(t *testing.T) {
	sets := []map[string]string{{"0": "one", "same": "two", "empty": ""}, {"same": "three", "0": "four"}}
	got := MergeRedactionValues(sets...)
	if len(got) != 4 || Redact("one two three four", got) != "[REDACTED] [REDACTED] [REDACTED] [REDACTED]" {
		t.Fatal(got)
	}
	if sets[0]["same"] != "two" || sets[1]["same"] != "three" {
		t.Fatal("union mutated credential maps")
	}
}

type typedOutputAction struct{}

func (typedOutputAction) Admission(context.Context, map[string]*Workflow) (map[string]any, error) {
	return map[string]any{}, nil
}
func (typedOutputAction) RunAction(_ context.Context, q ActionRequest) (map[string]any, error) {
	return map[string]any{"messages": []string{q.Secrets["token"]}, "metadata": map[string]string{"token": q.Secrets["token"]}}, nil
}

func TestTypedActionOutputsAreRedactedBeforePersistence(t *testing.T) {
	const secret = "private-action-output-token"
	e, store := durableExecutor(t, "jobs: {x: {steps: [{uses: workspace/snapshot}]}}\n", nil)
	e.Actions = typedOutputAction{}
	run, err := e.Run(t.Context(), RunRequest{Ref: "workflows/main.yml", Secrets: map[string]string{"token": secret}})
	if err != nil {
		t.Fatal(err)
	}
	saved, _, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := store.Attempts(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{run, saved, attempts} {
		raw, err := json.Marshal(value)
		if err != nil || strings.Contains(string(raw), secret) || !strings.Contains(string(raw), "[REDACTED]") {
			t.Fatal("typed action output leaked or lost its receipt", string(raw), err)
		}
	}
}
