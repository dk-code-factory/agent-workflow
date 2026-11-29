package clirunner

import (
	"encoding/json"
	"strings"
	"testing"
	"unsafe"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestInspectPlanSelectedSkillWorkspaceTextBoundary(t *testing.T) {
	for _, variant := range []string{"boundary", "over", "scoped-boundary", "scoped-outside"} {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			workspace := strings.Repeat("x", 64<<10)
			if variant == "over" {
				workspace += "x"
			}
			if strings.HasPrefix(variant, "scoped-") {
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "    model: reader-model", "    workspace: safe\n    model: reader-model", 1)
				})
				workspace = "safe/" + strings.Repeat("x", (64<<10)-len("safe/"))
				if variant == "scoped-outside" {
					workspace = "other/" + strings.Repeat("x", (64<<10)-len("other/"))
				}
			}
			replacePlanSource(&request, request.Workflow, func(s string) string {
				return strings.Replace(s, "prompt: Review", "prompt: Review, workspace: '"+workspace+"'", 1)
			})
			report := inspectTestPlan(t, request)
			if len(report.Occurrences) != 1 {
				t.Fatal("workspace occurrence disappeared", report)
			}
			occurrence := report.Occurrences[0]
			valid := variant == "boundary" || variant == "scoped-boundary"
			if valid {
				if !report.Admitted || occurrence.SelectedSkill == nil || occurrence.Workspace != request.Workspace+"/"+workspace {
					t.Fatal("valid boundary lost workspace or role scope", occurrence.Reason)
				}
			} else {
				reason := "invalid_skill_controls"
				if variant == "scoped-outside" {
					reason = "unsupported_workspace_controls"
				}
				if report.Admitted || report.Identity != "" || occurrence.Reason != reason || occurrence.SelectedSkill != nil {
					t.Fatal("invalid workspace gained selected evidence", occurrence.Reason)
				}
			}
		})
	}
}

func TestPlanOccurrenceWorkspaceReusesSelectedConstruction(t *testing.T) {
	for _, variant := range []string{"selected", "default", "relative", "absolute"} {
		t.Run(variant, func(t *testing.T) {
			base, roleWorkspace := "/workspace", "/role-scope"
			task := workflows.NativePlanTask{}
			want := roleWorkspace
			switch variant {
			case "selected":
				task.Workspace = "../unused-raw-control"
				want = strings.Clone("/workspace/nested")
				task.Skill = &workflows.SkillInvocation{Workspace: want}
			case "relative":
				task.Workspace, want = "nested", "/workspace/nested"
			case "absolute":
				task.Workspace, want = "/absolute", "/absolute"
			}
			got := planOccurrenceWorkspace(base, roleWorkspace, task)
			if got != want {
				t.Fatal("workspace resolution changed", got, want)
			}
			if variant == "selected" {
				allocations := testing.AllocsPerRun(10, func() { got = planOccurrenceWorkspace(base, roleWorkspace, task) })
				if allocations != 0 || unsafe.StringData(got) != unsafe.StringData(want) {
					t.Fatal("selected workspace was joined again", allocations)
				}
			}
		})
	}
}

func TestInspectPlanRepeatedSelectedWorkspaceKeepsSharedText(t *testing.T) {
	request := selectedSkillPlanFixture()
	request.Workspace = "/" + strings.Repeat("w", 1023)
	step := "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, workspace: nested, skill: {input: selected, arguments: Review, resources: [note.txt], evidence: {invocation: required}}}}"
	steps := make([]string, 12)
	for i := range steps {
		steps[i] = step
	}
	replacePlanSource(&request, request.Workflow, func(string) string {
		return "on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string}}}}\njobs: {review: {steps: [" + strings.Join(steps, ",") + "]}}"
	})
	report := inspectTestPlan(t, request)
	if !report.Admitted || len(report.Occurrences) != len(steps) {
		t.Fatal("repeated selected workspace was rejected", report)
	}
	first := report.Occurrences[0].Workspace
	for _, occurrence := range report.Occurrences {
		if occurrence.SelectedSkill == nil || occurrence.Workspace != request.Workspace+"/nested" || unsafe.StringData(first) != unsafe.StringData(occurrence.Workspace) {
			t.Fatal("report lost cached selected workspace", occurrence.Reason)
		}
	}
}

func TestInspectPlanRejectsDecodedDefaultCredentialsBeforeIdentities(t *testing.T) {
	for _, variant := range []string{"string-tab", "string-unicode-space", "nested-value", "decoded-key", "array-value", "plain-string", "plain-object", "plain-key", "supplied-override"} {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			delete(request.Inputs, "subject")
			typeName, value := "string", `"Bearer\tabcdefghijklmnop"`
			switch variant {
			case "string-unicode-space":
				value = `"Bearer\u0020abcdefghijklmnop"`
			case "nested-value":
				typeName, value = "object", `{nested: ["Bearer\tabcdefghijklmnop"]}`
			case "decoded-key":
				typeName, value = "object", `{"Bearer\tabcdefghijklmnop": ordinary}`
			case "array-value":
				typeName, value = "array", `["Bearer\tabcdefghijklmnop"]`
			case "plain-string":
				value = `"Review\tproposal"`
			case "plain-object":
				typeName, value = "object", `{name: "Review\tproposal", nested: {count: 12}}`
			case "plain-key":
				typeName, value = "object", `{"plain\tkey": Review}`
			}
			replacePlanSource(&request, request.Workflow, func(s string) string {
				return strings.Replace(s, "subject: {type: string}", "subject: {type: "+typeName+", default: "+value+"}", 1)
			})
			if variant == "supplied-override" {
				request.Inputs["subject"] = "ordinary"
			}
			report := inspectTestPlan(t, request)
			valid := strings.HasPrefix(variant, "plain-") || variant == "supplied-override"
			if valid {
				if !report.Admitted || report.Identity == "" || len(report.Occurrences) != 1 || report.Occurrences[0].SelectedSkill == nil {
					t.Fatal("valid decoded input or override was narrowed", report)
				}
			} else {
				raw, err := json.Marshal(report)
				if err != nil {
					t.Fatal(err)
				}
				if report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 || len(report.Roles) != 0 || len(report.Occurrences) != 0 || report.SkillBindings != nil || len(report.Diagnostics) != 1 || report.Diagnostics[0] != "input_identity_unverified" || strings.Contains(string(raw), "abcdefghijklmnop") {
					t.Fatal("decoded default reached public identities", report)
				}
			}
		})
	}
}
