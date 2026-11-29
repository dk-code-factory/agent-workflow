package clirunner

import (
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func addPlanSource(request *PlanAdmissionRequest, name, data string) {
	request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: name, Mode: 0644, Data: []byte(data)}})
}

func TestInspectPlanCatalogValidatesEveryMemberAndSelection(t *testing.T) {
	for _, variant := range []string{"literal", "input", "nonstring-choice", "missing-member", "malformed-member", "unsupported-member", "unknown-choice", "state-choice", "missing-choice-input", "absolute-member", "unselected-repair-policy"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			selection := "review"
			if variant == "input" {
				selection = "${{ inputs.choice }}"
				request.InputsClassification = "nonsecret"
				request.Inputs = map[string]any{"choice": "review"}
			}
			if variant == "nonstring-choice" {
				selection = "${{ inputs.choice }}"
				request.InputsClassification = "nonsecret"
				request.Inputs = map[string]any{"choice": true}
			}
			if variant == "unknown-choice" {
				selection = "${{ inputs.choice }}"
				request.InputsClassification = "nonsecret"
				request.Inputs = map[string]any{"choice": "unknown"}
			}
			if variant == "state-choice" {
				selection = "${{ steps.previous.outputs.role }}"
			}
			if variant == "missing-choice-input" {
				selection = "${{ inputs.choice }}"
			}
			replacePlanSource(&request, request.Workflow, func(string) string {
				return "jobs: {work: {steps: [{uses: agent/run, with: {agent: {select: '" + selection + "', definitions: {review: reviewer.yaml, other: other.yaml}}, prompt: Work}}]}}\n"
			})
			addPlanSource(&request, "workflows/other.yaml", "name: other\ndescription: Other\ninstructions: Review\n")
			switch variant {
			case "missing-member":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "other.yaml", "missing.yaml", 1) })
			case "malformed-member":
				replacePlanSource(&request, "workflows/other.yaml", func(string) string { return "name: incomplete\n" })
			case "unsupported-member":
				replacePlanSource(&request, "workflows/other.yaml", func(s string) string { return s + "reasoning-effort: high\n" })
			case "absolute-member":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "other.yaml", "/other.yaml", 1) })
			case "unselected-repair-policy":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
				replacePlanSource(&request, "workflows/other.yaml", func(s string) string { return s + "tool-policy: read-only\n" })
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "prompt: Work", "prompt: Work, output: json", 1) })
			}
			report := inspectTestPlan(t, request)
			positive := variant == "literal" || variant == "input"
			if report.Admitted != positive || positive && report.Occurrences[0].CatalogSelection != "review" || !positive && report.Identity != "" {
				t.Fatal("catalog did not validate all members before binding exact selection", variant, report)
			}
			if variant == "unsupported-member" || variant == "unselected-repair-policy" {
				if report.Occurrences[0].Reason != "unsupported_catalog_member_controls" {
					t.Fatal("unselected member escaped actual role policy", report)
				}
			}
		})
	}
}
