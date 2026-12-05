package prfix

import (
	"encoding/json"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestReadOnlyObservationEvidenceSurvivesChangedResumeResult(t *testing.T) {
	r := &Runtime{Root: t.TempDir()}
	in := ActionInput{Plan: "retained-plan"}
	first := ActionOutput{Report: "original-generation-ci-report"}
	later := ActionOutput{Report: "resumed-generation-ci-report"}
	ac := workflows.ActionContext{OperationKey: "same-logical-operation", Generation: 1}
	for _, name := range []string{"ci", "status", "completion"} {
		original, err := r.saveAction(name, ac, in, first)
		if err != nil {
			t.Fatal(err)
		}
		ac.Generation++
		resumed, err := r.saveAction(name, ac, in, later)
		if err != nil {
			t.Fatalf("%s resumed observation conflicts with original: %v", name, err)
		}
		if resumed == original {
			t.Fatal("different observations overwrite evidence")
		}
		for path, want := range map[string]ActionOutput{original: first, resumed: later} {
			var got ActionOutput
			if err = readJSON(path, &got); err != nil || digest(got) != digest(want) {
				t.Fatal("observation bytes changed", got, err)
			}
		}
		again, err := r.saveAction(name, ac, in, later)
		if err != nil || again != resumed {
			t.Fatal("same observation lost identity", again, err)
		}
	}
	// Mutation reconciliation must still have one immutable operation result.
	if _, err := r.saveAction("publish", ac, in, first); err != nil {
		t.Fatal(err)
	}
	if _, err := r.saveAction("publish", ac, in, later); err == nil {
		t.Fatal("mutation output was replaced")
	}
}

func TestReadOnlyEvidenceSurvivesCheckpointJSONRoundTrip(t *testing.T) {
	r := &Runtime{Root: t.TempDir()}
	ac := workflows.ActionContext{OperationKey: "retained-task-prepare"}
	out := ActionOutput{TaskInput: map[string]any{"assignment": struct {
		Z string `json:"z"`
		A string `json:"a"`
	}{"last", "first"}}}
	path, err := r.saveAction("task_prepare", ac, ActionInput{}, out)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint ActionOutput
	if err = json.Unmarshal(jsonBytes(out), &checkpoint); err != nil {
		t.Fatal(err)
	}
	again, err := r.saveAction("task_prepare", ac, ActionInput{}, checkpoint)
	if err != nil || again != path {
		t.Fatal("checkpoint decoding changed evidence identity", again, path, err)
	}
}
