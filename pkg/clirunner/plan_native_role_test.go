package clirunner

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// One unchanged workspace admits two different control sets independently.
// A definition's name/select expression never supplies the configured role.
func scopedRolePlanFixture() PlanAdmissionRequest {
	r := nativePlanFixture()
	replacePlanSource(&r, "agents.yml", func(s string) string {
		return strings.Replace(s, "  writer:\n", "  coder:\n    provider: codex-app-server\n    model: coder-model\n    authentication: {mode: native}\n  writer:\n", 1)
	})
	return r
}

func TestInspectPlanScopedNativeRoleControlsAndDefault(t *testing.T) {
	r := scopedRolePlanFixture()
	before, _ := json.Marshal(r)
	defaultPlan := inspectTestPlan(t, r)
	after, _ := json.Marshal(r)
	if string(before) != string(after) {
		t.Fatal("inspection changed captured source")
	}
	if !defaultPlan.Admitted || defaultPlan.SelectedRole != "reader" || defaultPlan.RoleSelection != "configured-default-for-all-occurrences" {
		t.Fatal(defaultPlan)
	}
	r.NativeRole = "writer"
	explicit := inspectTestPlan(t, r)
	if !explicit.Admitted || explicit.SelectedRole != "writer" || explicit.Identity == defaultPlan.Identity || explicit.RoleSelection != "explicit-configured-role-for-all-occurrences" || len(explicit.Occurrences[0].NativeTools) != 0 || explicit.Occurrences[0].Model != "writer-model" {
		t.Fatal(explicit)
	}
	r.NativeRole = "reader"
	if p := inspectTestPlan(t, r); !p.Admitted || p.Identity == defaultPlan.Identity {
		t.Fatal("explicit/default intent conflated", p)
	}
	// The immutable configuration selects reader; coder supports effort but cannot
	// borrow the Claude read-only policy. Neither role's grants are combined.
	r.NativeRole = "coder"
	if p := inspectTestPlan(t, r); p.Bound || p.Admitted || p.SelectedRole != "coder" {
		t.Fatal("Codex borrowed read-only policy", p)
	}
	replacePlanSource(&r, "workflows/reviewer.yaml", func(string) string {
		return "name: reviewer\ndescription: Review\ninstructions: Inspect\nreasoning-effort: high\n"
	})
	coder := inspectTestPlan(t, r)
	if !coder.Admitted || coder.SelectedRole != "coder" || coder.SelectedRuntime != "codex-app-server@"+CodexProtocolVersion || coder.Occurrences[0].Effort != "high" {
		t.Fatal(coder)
	}
	r.NativeRole = "reader"
	if p := inspectTestPlan(t, r); p.Bound || p.Admitted {
		t.Fatal("Claude borrowed effort support", p)
	}
	// No file, executable or credential lookup occurs even for unavailable paths.
	r.NativeRole = "missing"
	if p := inspectTestPlan(t, r); p.Bound || p.Identity != "" || !reflect.DeepEqual(p.Diagnostics, []string{"unsupported_selected_native_role"}) {
		t.Fatal(p)
	}
	r = scopedRolePlanFixture()
	for _, name := range []string{"../reader", "reader\n", strings.Repeat("r", 129)} {
		r.NativeRole = name
		if p := inspectTestPlan(t, r); p.Bound || p.Identity != "" {
			t.Fatal("invalid role bound", p)
		}
	}
}

func TestScopedNativeRoleCaptureAndActualRunnerComparison(t *testing.T) {
	r := scopedRolePlanFixture()
	r.NativeRole = "writer"
	source, err := workflows.CaptureNativePlan(t.Context(), r.Sources, workflows.NativePlanSelection{NativeRole: r.NativeRole, Workspace: r.Workspace})
	if err != nil {
		t.Fatal(err)
	}
	c := &capturedPlan{request: r, sources: source}
	ambient, err := c.workspaceConfig()
	if err != nil {
		t.Fatal(err)
	}
	runner := &Runner{Config: ambient, Workspace: r.Workspace}
	if p := runner.InspectPlanRuntime(t.Context(), r); p.SelectionBinding != "actual-configured-runner" || p.SelectedRole != "writer" {
		t.Fatal(p)
	}
	if runner.Config.NativeRole() != "reader" {
		t.Fatal("ambient runner mutated")
	}
	selected, err := c.executionConfig()
	if err != nil || selected.NativeRole() != "writer" {
		t.Fatal(selected, err)
	}
	// Changing the configured default is still drift even when it equals the
	// requested role. The ambient runner must match the original capture exactly.
	runner.Config = selected
	if p := runner.InspectPlanRuntime(t.Context(), r); p.SelectionBinding != "unverified" {
		t.Fatal("default drift hidden", p)
	}
	runner.Config = ambient
	changed := runner.Config.Agents["writer"]
	changed.Model = "changed"
	runner.Config.Agents["writer"] = changed
	if p := runner.InspectPlanRuntime(t.Context(), r); p.SelectionBinding != "unverified" {
		t.Fatal("role drift hidden", p)
	}
	rec := source.Record()
	rec.Selection.NativeRole = "reader"
	if _, err := workflows.RestoreNativePlan(t.Context(), rec); err == nil {
		t.Fatal("retained role changed without invalidating capture")
	}
}
