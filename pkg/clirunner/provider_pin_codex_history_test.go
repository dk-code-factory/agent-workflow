package clirunner

import (
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"reflect"
	"testing"
)

func TestCodexPinHistoryReadOnlyControlsAndCurrentAdmission(t *testing.T) {
	role := Agent{Provider: "codex-app-server", Model: "gpt-5.4", Sandbox: "read-only"}
	runner := func(a Agent) *Runner {
		return &Runner{Config: Config{AgentRuntime: "reviewer-runtime", Agents: map[string]Agent{"reviewer-runtime": a}}}
	}
	fresh := &workflows.SkillInvocation{Version: 1, Binding: workflows.SkillBinding{Version: 1, Name: "probe", Entry: "skills/probe/SKILL.md", Assets: &workflows.AssetBundle{}}, Model: "gpt-5.4"}
	old, err := original172AdmitSkillTaskControls(role, fresh)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if old.Profile != "codex-app-server@0.172.0/local-skill-no-delegation-v1" {
		t.Fatal("original writer profile changed")
	}
	if err = runner(role).ValidateRetainedSkillTask(old); err != nil {
		t.Fatal("original retained controls refused", err)
	}
	after, _ := json.Marshal(old)
	if string(after) != string(raw) {
		t.Fatal("historical plan rewritten")
	}
	if _, err = admitSkillTaskControls(role, old); err == nil {
		t.Fatal("old profile acquired current execution authority")
	}
	current, err := admitSkillTaskControls(role, fresh)
	if err != nil || current.Profile != "codex-app-server@0.173.0/local-skill-no-delegation-v1" || reflect.DeepEqual(current, old) {
		t.Fatal("new admission failed exact current pin", current, err)
	}
	for _, injury := range []string{"profile", "provider", "sandbox", "arguments", "children", "effort", "effective-tools", "continuation"} {
		t.Run(injury, func(t *testing.T) {
			var changed workflows.SkillInvocation
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			configured := role
			switch injury {
			case "profile":
				changed.Profile = "codex-app-server@0.173.0/local-skill-no-delegation-v1"
			case "provider":
				configured.Provider = "claude-sdk"
			case "sandbox":
				configured.Sandbox = "danger-full-access"
			case "arguments":
				changed.Arguments = "new task data"
			case "children":
				changed.Children = []workflows.SkillChild{{Name: "foreign"}}
			case "effort":
				changed.Effort = "high"
			case "effective-tools":
				changed.EffectiveTools = []string{"Read"}
			case "continuation":
				changed.ContinuationRequiresEvidence = false
			}
			if err := runner(configured).ValidateRetainedSkillTask(&changed); err == nil {
				t.Fatal("changed original controls accepted")
			}
		})
	}
}
