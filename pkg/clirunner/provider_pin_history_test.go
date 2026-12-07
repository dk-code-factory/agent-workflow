package clirunner

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestProviderPinHistoryNativeControlsRemainReadOnly(t *testing.T) {
	role := Agent{Provider: "claude-sdk", Model: "claude-sonnet-4-6", Tools: []string{"Read"}}
	r := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": role}}}
	for _, kind := range []string{"high", "read-only"} {
		t.Run(kind, func(t *testing.T) {
			d := &workflows.AgentDefinition{Name: "original", Bytes: "original source", Model: "claude-sonnet-4-6"}
			if kind == "high" {
				d.ReasoningEffort = "high"
			} else {
				d.ToolPolicy = "read-only"
			}
			old, err := legacyOracleAdmitNativeTaskControls(role, d)
			if err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(old)
			if err = r.ValidateRetainedNativeTask(old); err != nil {
				t.Fatal("original controls unreadable", err)
			}
			after, _ := json.Marshal(old)
			if string(before) != string(after) {
				t.Fatal("historical definition rewritten")
			}
			if _, err = admitNativeTaskControls(role, old); err == nil {
				t.Fatal("old controls granted a new current turn")
			}
			current, err := admitNativeTaskControls(role, d)
			if err != nil || reflect.DeepEqual(current, old) {
				t.Fatal("new admission did not use new profile", current, err)
			}
			for _, injury := range []string{"model", "provider", "effort", "tools"} {
				copy := *old
				configured := role
				switch injury {
				case "model":
					if kind == "high" {
						copy.Model = "foreign-model"
					} else {
						copy.ToolPolicy = "foreign-policy"
					}
				case "provider":
					configured.Provider = "codex-app-server"
					configured.Tools = nil
				case "effort":
					copy.ReasoningEffort = "medium"
				case "tools":
					if kind == "read-only" {
						configured.Tools = []string{"Read", "Grep"}
					} else {
						copy.ToolPolicy = "read-only"
					}
				}
				foreign := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": configured}}}
				if err = foreign.ValidateRetainedNativeTask(&copy); err == nil {
					t.Fatal("changed retained controls accepted", injury)
				}
			}
		})
	}
}

func TestProviderPinHistorySelectedControlsRemainReadOnly(t *testing.T) {
	role := Agent{Provider: "claude-sdk", Model: "claude-sonnet-4-6", Tools: []string{"Read"}}
	r := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": role}}}
	for _, child := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "required-child"}[child], func(t *testing.T) {
			p := &workflows.SkillInvocation{Version: 1, Binding: workflows.SkillBinding{Version: 1, Name: "probe", Entry: "skills/probe/SKILL.md", Assets: &workflows.AssetBundle{}}, Model: "claude-sonnet-4-6"}
			if child {
				p.Children = []workflows.SkillChild{{Name: "review", Type: "aw-child-review", Prompt: "Review original resource", Description: "Original review", Tools: []string{"Read"}, Resources: []string{"reference.txt"}, Model: "claude-sonnet-4-6", MaxTurns: 2, MaxCalls: 1}}
			}
			old, err := legacyOracleAdmitSkillTaskControls(role, p)
			if err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(old)
			if err = r.ValidateRetainedSkillTask(old); err != nil {
				t.Fatal("original selected controls unreadable", err)
			}
			after, _ := json.Marshal(old)
			if string(before) != string(after) {
				t.Fatal("historical selected controls rewritten")
			}
			if _, err = admitSkillTaskControls(role, old); err == nil {
				t.Fatal("historical selected plan admitted for a new current turn")
			}
			for _, injury := range []string{"profile", "provider", "grant", "child-effort"} {
				var copy workflows.SkillInvocation
				if err = json.Unmarshal(before, &copy); err != nil {
					t.Fatal(err)
				}
				configured := role
				switch injury {
				case "profile":
					copy.Profile = "foreign-profile"
				case "provider":
					configured.Provider = "codex-app-server"
					configured.Tools = nil
				case "grant":
					configured.Tools = []string{"Read", "Bash"}
				case "child-effort":
					if child {
						copy.Children[0].Effort = "low"
					} else {
						copy.ResolvedEffort = "high"
					}
				}
				foreign := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": configured}}}
				if err = foreign.ValidateRetainedSkillTask(&copy); err == nil {
					t.Fatal("changed original selected controls accepted", injury)
				}
			}
		})
	}
}
