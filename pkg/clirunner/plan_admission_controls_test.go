package clirunner

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestInspectPlanRejectsStaticSourceAndPayloadMismatches(t *testing.T) {
	for _, tc := range []struct {
		name, workflow, reason string
	}{
		{"absolute-definition", "jobs: {review: {steps: [{uses: agent/run, with: {agent: /reviewer.yaml, prompt: Review}}]}}", "invalid_definition_reference"},
		{"empty-prompt", "jobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: ''}}]}}", "invalid_prompt_controls"},
		{"encoded-input", "jobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: x, input: '" + strings.Repeat("&", 200000) + "'}}]}}", "invalid_prompt_controls"},
		{"retained-parent-binding", "on: {workflow_call: {inputs: {choice: {type: number, default: 42}}}}\nstep-definitions: {inspect: {parameters: {unused: {type: string, required: true}}, step: {sequence: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}}}\njobs: {review: {steps: [{id: inspect, use-definition: inspect, with: {unused: '${{ inputs.choice }}'}}]}}", "unresolved_reuse_bindings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := nativePlanFixture()
			replacePlanSource(&request, request.Workflow, func(string) string { return tc.workflow })
			report := inspectTestPlan(t, request)
			if report.Admitted || report.Identity != "" || len(report.Occurrences) != 1 {
				t.Fatal("rejected static source received whole-plan identity", report)
			}
			task := report.Occurrences[0]
			if task.Status != "unadmitted" || task.Reason != tc.reason || task.DefinitionDigest != "" || task.OutputDigest != "" {
				t.Fatal("rejected static source received resolved control identity", task)
			}
		})
	}
}

func TestInspectPlanBoundsRepeatedInstructionExpansion(t *testing.T) {
	request := nativePlanFixture()
	refs := strings.Repeat("role.md, ", 4095) + "role.md"
	replacePlanSource(&request, request.Config, func(s string) string {
		return strings.Replace(s, "instructions: [role.md]", "instructions: ["+refs+"]", 1)
	})
	replacePlanSource(&request, "role.md", func(string) string { return strings.Repeat("x", 1<<20) })
	// Only one bounded resource is captured. Preflight counts references before
	// allocating expanded text; this fixture never constructs the large result.
	before, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	report := inspectTestPlan(t, request)
	if report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 || !reflect.DeepEqual(report.Diagnostics, []string{"invalid_instruction_resource"}) {
		t.Fatal("repeated instructions escaped the expansion budget", report)
	}
	after, err := json.Marshal(request)
	if err != nil || string(before) != string(after) {
		t.Fatal("failed preflight mutated captured inputs", err)
	}
}
