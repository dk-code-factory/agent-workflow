package clirunner

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestInspectPlanSelectedSkillStructuralRuntimeEvidenceSeparation(t *testing.T) {
	for _, provider := range []string{"claude-sdk", "codex-app-server"} {
		for _, capture := range []string{"missing-metadata", "matching-metadata", "malformed-metadata", "wrong-version", "bridge-only"} {
			t.Run(provider+"/"+capture, func(t *testing.T) {
				request := selectedSkillPlanFixture()
				role := Agent{Provider: provider, Model: "reader-model", Tools: []string{"Read"}}
				if provider == "codex-app-server" {
					role.Tools = nil
					replacePlanSource(&request, request.Config, func(string) string {
						return "agent-runtime: reader\nagents:\n  reader:\n    provider: codex-app-server\n    model: reader-model\n    authentication: {mode: native}\n"
					})
					replacePlanSource(&request, request.Workflow, func(s string) string {
						return strings.Replace(s, "arguments: 'Review ${{ inputs.subject }}', ", "", 1)
					})
				}
				baseline := inspectTestPlan(t, request)
				assertPlanRuntimeUnverified(t, baseline)
				setPlanRuntimeCapture(&request, capture)
				before, _ := json.Marshal(request)
				report := inspectTestPlan(t, request)
				assertPlanRuntimeUnverified(t, report)
				plan, err := workflows.InspectNativePlan(t.Context(), request.Sources, request.Workflow, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace})
				if err != nil || len(plan.Tasks) != 1 || plan.Tasks[0].Skill == nil {
					t.Fatal("captured selected skill was not resolved", plan, err)
				}
				invocation := *plan.Tasks[0].Skill
				binding, err := plan.SkillBinding(plan.Tasks[0].SkillBinding)
				if err != nil {
					t.Fatal(err)
				}
				invocation.Binding = *binding
				if plan.Tasks[0].SkillDefaultModel {
					invocation.Model = role.Model
				}
				shared, err := admitSkillTaskControls(role, &invocation)
				skill := report.Occurrences[0].SelectedSkill
				if err != nil || skill == nil || skill.Identity != planDigest(shared) || skill.Profile != shared.Profile || skill.ContinuationRequiresEvidence != shared.ContinuationRequiresEvidence {
					t.Fatal("structural skill evidence disagreed with shared pure admission", skill, shared, err)
				}
				if capture == "matching-metadata" {
					if report.Identity != baseline.Identity {
						t.Fatal("unchanged selected-skill capture changed identity", report, baseline)
					}
				} else if report.Identity == baseline.Identity || report.Roles[0].Identity == baseline.Roles[0].Identity {
					t.Fatal("changed runtime capture retained selected-skill plan or role identity", report, baseline)
				}
				after, _ := json.Marshal(request)
				if string(before) != string(after) {
					t.Fatal("inspection mutated selected-skill capture")
				}
			})
		}
	}
}
