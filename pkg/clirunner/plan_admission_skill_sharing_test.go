package clirunner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestInspectPlanSelectedSkillEvidenceScalesWithOccurrences(t *testing.T) {
	var singleBytes int
	for _, count := range []int{1, 12} {
		request := selectedSkillPlanFixture()
		request.Inputs["alias"] = map[string]any{"directory": "/captured/review"}
		request.Skills = append(request.Skills, workflows.NativePlanSkill{Input: "alias", Prefix: "captures/review"})
		var steps []string
		for i := 0; i < count; i++ {
			input := "selected"
			if i%2 != 0 {
				input = "alias"
			}
			steps = append(steps, "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, skill: {input: "+input+", arguments: Review, resources: [notes], evidence: {invocation: required}}}}")
		}
		replacePlanSource(&request, request.Workflow, func(string) string {
			return "on: {workflow_call: {inputs: {selected: {type: skill, required: true}, alias: {type: skill, required: true}, subject: {type: string}}}}\njobs: {review: {steps: [" + strings.Join(steps, ",") + "]}}"
		})
		for i := 0; i < 128; i++ {
			request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: fmt.Sprintf("captures/review/notes/%03d.txt", i), Mode: 0644, Data: []byte("note")}})
		}
		report := inspectTestPlan(t, request)
		if !report.Admitted || len(report.Occurrences) != count || report.SkillBindings == nil || len(report.SkillBindings.Bindings) != 1 || len(report.SkillBindings.Assets) != 130 {
			t.Fatal("aliased repeated occurrences duplicated or lost assets", count, report)
		}
		ref := report.Occurrences[0].SelectedSkill.BindingRef
		binding, err := report.SkillBindings.Binding(ref)
		if err != nil || len(binding.Assets.Entries) != 130 {
			t.Fatal("compact evidence lost complete projection", err)
		}
		for _, occurrence := range report.Occurrences {
			if occurrence.SelectedSkill == nil || occurrence.SelectedSkill.BindingRef != ref || len(occurrence.SelectedSkill.Binding.Assets.Entries) != 0 {
				t.Fatal("occurrence retained a repeated full manifest", occurrence)
			}
		}
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			SkillBindings workflows.NativePlanSkillBindings `json:"skill_bindings"`
			Occurrences   []struct {
				SelectedSkill struct {
					BindingRef string          `json:"binding_ref"`
					Binding    json.RawMessage `json:"binding"`
				} `json:"selected_skill"`
			} `json:"occurrences"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		for _, occurrence := range wire.Occurrences {
			if len(occurrence.SelectedSkill.Binding) != 0 {
				t.Fatal("JSON repeated a binding instead of its reference")
			}
			actual, err := wire.SkillBindings.Binding(occurrence.SelectedSkill.BindingRef)
			if err != nil || actual.Assets.ID != binding.Assets.ID {
				t.Fatal("encoded reference lost exact assets", err)
			}
		}
		if count == 1 {
			singleBytes = len(raw)
		} else if len(raw) > singleBytes+(count-1)*4096 {
			t.Fatal("encoded evidence grew with repeated asset arrays", singleBytes, len(raw))
		}
		if count > 1 {
			first, second := report.Occurrences[0].SelectedSkill, report.Occurrences[1].SelectedSkill
			first.Resources[0] = "changed"
			first.Binding.Assets.ID = "changed"
			if second.Resources[0] != "notes" || second.Binding.Assets.ID == "changed" {
				t.Fatal("public occurrence controls shared mutable storage")
			}
		}
	}
}

func TestInspectPlanRejectsDecodedBearerCredentialsBeforeIdentities(t *testing.T) {
	for _, control := range []string{"input-value-tab", "input-key-tab", "source-path-tab", "source-content-tab", "workspace-tab", "prefix-tab", "input-value-space", "input-control-suffix", "plain-control-positive"} {
		t.Run(control, func(t *testing.T) {
			root := t.TempDir()
			marker := filepath.Join(root, "started")
			command := filepath.Join(root, "agent-command")
			if err := os.WriteFile(command, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700); err != nil {
				t.Fatal(err)
			}
			request := selectedSkillPlanFixture()
			replacePlanSource(&request, request.Config, func(s string) string {
				return strings.Replace(s, "provider: claude-sdk", "provider: claude-sdk\n    command: "+command, 1)
			})
			token := "Bearer\tabcdefghijklmnop"
			switch control {
			case "input-value-tab":
				request.Inputs["subject"] = token
			case "input-key-tab":
				request.Inputs[token] = "ordinary"
			case "source-path-tab":
				request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: "captures/review/" + token + ".txt", Mode: 0644, Data: []byte("ordinary")}})
			case "source-content-tab":
				replacePlanSource(&request, "captures/review/unselected.txt", func(string) string { return token })
			case "workspace-tab":
				request.Workspace = "/workspace/" + token
			case "prefix-tab":
				request.Skills[0].Prefix = "capture/" + token
			case "input-value-space":
				request.Inputs["subject"] = "Bearer abcdefghijklmnop"
			case "input-control-suffix":
				request.Inputs["subject"] = token + "\x00\n"
			case "plain-control-positive":
				request.Inputs["subject"] = "ordinary\tcontrol\ntext\x01"
			}
			report := inspectTestPlan(t, request)
			raw, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if control == "plain-control-positive" {
				if !report.Admitted || report.Identity == "" {
					t.Fatal("ordinary decoded control text was narrowed", report)
				}
			} else {
				reason := "input_identity_unverified"
				if strings.HasPrefix(control, "source-") {
					reason = "source_identity_unverified"
				}
				if report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 || len(report.Occurrences) != 0 || report.SkillBindings != nil || len(report.Diagnostics) != 1 || report.Diagnostics[0] != reason || strings.Contains(string(raw), "abcdefghijklmnop") {
					t.Fatal("decoded credential reached public evidence", control, string(raw))
				}
			}
			if _, err := os.Lstat(marker); !os.IsNotExist(err) {
				t.Fatal("inspection executed configured command", err)
			}
			if _, err := os.Lstat(filepath.Join(root, ".agent-workflow")); !os.IsNotExist(err) {
				t.Fatal("inspection created state", err)
			}
		})
	}
}
