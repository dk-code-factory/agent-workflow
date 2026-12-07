package workflows

import (
	"encoding/json"
	"os"
	"testing"
)

// These immutable records were exported only after the complete original037a
// selected reader passed. They are SCRIPTED interpreter/SQLite evidence, not
// runtime-provider evidence or permission to restore a foreign engine build.
func TestProviderPinHistoryLiteralSelectedRows(t *testing.T) {
	for _, name := range []string{"local", "required-child"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/provider-pin-history/sdk-0.3.332-selected-" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var original struct {
				Source     string                                 `json:"source_commit"`
				Worker     Worker                                 `json:"worker"`
				Message    WorkerMessage                          `json:"message"`
				Rows       nativeContinuationFrame                `json:"rows"`
				Projection HelperSelectedNativeDependencyEvidence `json:"projection"`
			}
			if err = decodeJSONWithNumbers(raw, &original); err != nil {
				t.Fatal(err)
			}
			if original.Source != "037a1746c8a39cc09ea77597cfa4b96410ccd86b" {
				t.Fatal("original provenance changed")
			}
			// The frame preserves original raw JSON bytes as base64. The outer
			// pretty-printed convenience fields are not the raw journal witness.
			if len(original.Rows["worker"]) != 1 || len(original.Rows["messages"]) != 1 {
				t.Fatal("original frame differs")
			}
			if err = decodeJSONWithNumbers(original.Rows["worker"][0].Raw, &original.Worker); err != nil {
				t.Fatal(err)
			}
			if err = decodeJSONWithNumbers(original.Rows["messages"][0].Raw, &original.Message); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(original)
			skill, ledger, children, err := selectedNativeLedger(original.Worker, original.Message, original.Rows)
			if err != nil || actionHash(skill) != actionHash(original.Projection.Skill) || actionHash(ledger) != actionHash(original.Projection.Evidence) || actionHash(children) != actionHash(original.Projection.Children) {
				t.Fatal("original selected evidence changed", err)
			}
			after, _ := json.Marshal(original)
			if string(before) != string(after) {
				t.Fatal("original rows were rewritten")
			}
			if name == "required-child" {
				copy := original.Worker
				plan := *copy.Skill
				plan.Profile = "claude-sdk@0.3.334/sonnet46-one-read-child-v1"
				copy.Skill = &plan
				if _, _, _, err = selectedNativeLedger(copy, original.Message, original.Rows); err == nil {
					t.Fatal("current profile borrowed old original accounting")
				}
				rows := nativeContinuationFrame{}
				for k, v := range original.Rows {
					rows[k] = append([]nativeContinuationRow(nil), v...)
				}
				for i, row := range rows["observations"] {
					if row.Key == original.Message.ID+"\x00final" {
						var u UsageObservation
						if err = decodeJSONWithNumbers(row.Raw, &u); err != nil {
							t.Fatal(err)
						}
						u.CounterBasis = ClaudeChildUsageBasis
						row.Raw, _ = json.Marshal(u)
						rows["observations"][i] = row
					}
				}
				if _, _, _, err = selectedNativeLedger(original.Worker, original.Message, rows); err == nil {
					t.Fatal("old profile borrowed current accounting")
				}
			}
		})
	}
}
