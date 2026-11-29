package clirunner

import (
	"strings"
	"testing"
)

func TestInspectPlanSelectedSkillBoundsRenderedArguments(t *testing.T) {
	for _, variant := range []string{"whole-boundary", "embedded-boundary", "repeated-over", "property"} {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			arguments := "${{ inputs.subject }}"
			want := strings.Repeat("x", 64<<10)
			request.Inputs["subject"] = want
			switch variant {
			case "embedded-boundary":
				request.Inputs["subject"] = strings.Repeat("x", (64<<10)-2)
				arguments = "[${{ inputs.subject }}]"
				want = "[" + request.Inputs["subject"].(string) + "]"
			case "repeated-over":
				// Bounded fixture: the old renderer would allocate only 66 KiB.
				request.Inputs["subject"] = strings.Repeat("x", 33<<10)
				arguments = "${{ inputs.subject }}${{ inputs.subject }}"
			case "property":
				request.Inputs["subject"] = map[string]any{"name": "nested proposal"}
				arguments, want = "Review ${{ inputs.subject.name }}", "Review nested proposal"
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "subject: {type: string}", "subject: {type: object}", 1)
				})
			}
			replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "Review ${{ inputs.subject }}", arguments, 1) })
			report := inspectTestPlan(t, request)
			if len(report.Occurrences) != 1 {
				t.Fatal("selected occurrence disappeared", report)
			}
			occurrence := report.Occurrences[0]
			if variant == "repeated-over" {
				if report.Admitted || report.Identity != "" || occurrence.Reason != "invalid_skill_controls" || occurrence.SelectedSkill != nil {
					t.Fatal("oversized interpolation gained admission evidence", report)
				}
			} else if !report.Admitted || occurrence.SelectedSkill == nil || occurrence.SelectedSkill.ArgumentsDigest != planDigest(want) {
				t.Fatal("supported rendered arguments changed", report)
			}
		})
	}
}

func TestInspectPlanBoundsUnusedSelectionClassification(t *testing.T) {
	request := nativePlanFixture()
	request.InputsClassification = strings.Repeat("<", (1<<20)+1)
	report := inspectTestPlan(t, request)
	if report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 {
		t.Fatal("unbounded unused header acquired public identities", report)
	}
}
