package clirunner

import (
	"strings"
	"testing"
)

func TestInspectPlanSelectedSkillKeepsRepeatedTextBindings(t *testing.T) {
	for _, variant := range []string{"same", "distinct"} {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			subject := strings.Repeat("p", 4096)
			request.Inputs["subject"] = subject
			var steps []string
			for i := 0; i < 12; i++ {
				prefix := "x"
				if variant == "distinct" && i == 11 {
					prefix = "y"
				}
				steps = append(steps, "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, skill: {input: selected, arguments: '"+prefix+"${{ inputs.subject }}', resources: [note.txt], evidence: {invocation: required}}}}")
			}
			replacePlanSource(&request, request.Workflow, func(string) string {
				return "on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string}}}}\njobs: {review: {steps: [" + strings.Join(steps, ",") + "]}}"
			})
			report := inspectTestPlan(t, request)
			if !report.Admitted || len(report.Occurrences) != len(steps) {
				t.Fatal("repeated valid text lost admission", report)
			}
			for i, occurrence := range report.Occurrences {
				prefix := "x"
				if variant == "distinct" && i == 11 {
					prefix = "y"
				}
				if occurrence.SelectedSkill == nil || occurrence.SelectedSkill.ArgumentsDigest != planDigest(prefix+subject) {
					t.Fatal("text sharing changed exact occurrence evidence", i, occurrence)
				}
			}
			report.Occurrences[0].SelectedSkill.Resources[0] = "changed"
			if report.Occurrences[1].SelectedSkill.Resources[0] != "note.txt" {
				t.Fatal("shared text coupled mutable public controls")
			}
		})
	}
}
