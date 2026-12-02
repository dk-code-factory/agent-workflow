package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// This uses the installed Python bridge, real configured controller, actual
// clirunner SDK transport and durable store. Only the external SDK is scripted.
func TestDispatcherInstalledScopedNativeRoles(t *testing.T) {
	if buildinfo.Dirty != "false" || len(buildinfo.Commit) != 40 || len(buildinfo.SourceFingerprint) != 64 {
		t.Skip("requires recorded test binary metadata; no provider or publication calls")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatal("deterministic protocol fixture requires node")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	workflow := "on: {workflow_call: {inputs: {mode: {type: string, required: true}}}}\njobs: {work: {steps: [{id: result, uses: agent/run, with: {agent: validator.yaml, prompt: '${{ inputs.mode }}', turns: 3, output: {format: json, repair-attempts: 0}}}]}}\n"
	readonly := installedSessionPackage(t, "name: fixture-validator\ndescription: Validate configuration\ninstructions: Return typed evidence\ntool-policy: read-only\n", workflow)
	effort := installedSessionPackage(t, "name: fixture-reviewer\ndescription: Review configuration\ninstructions: Inspect the proposal\nreasoning-effort: high\n", workflow)
	workspace := sessionWorkspace(t)
	cfg := "agent-runtime: coder\nagents:\n  coder:\n    provider: codex-app-server\n    model: coder-model\n    command: /must-not-execute-prospective-codex\n    authentication: {mode: native}\n  configuration:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: configuration-model\n    tools: []\n    authentication: {mode: native, credential-env: DISPATCH_FIXTURE_TOKEN}\n  unavailable:\n    provider: claude-sdk\n    bridge: missing/bridge.mjs\n    model: unavailable-model\n    tools: []\n    authentication: {mode: native, credential-env: DISPATCH_FIXTURE_TOKEN}\n"
	// A same-provider alias is independently selectable, never authority union.
	cfg = strings.Replace(cfg, "  unavailable:\n", "  configuration_alias:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: configuration-model\n    tools: []\n    authentication: {mode: native, credential-env: DISPATCH_FIXTURE_TOKEN}\n  unavailable:\n", 1)
	// Captured metadata is structural input, not an availability attestation.
	// The wrong local SDK version is rejected by ordinary start preflight.
	cfg = strings.Replace(cfg, "missing/bridge.mjs", "unavailable/bridge.mjs", 1)
	for name, data := range map[string]string{
		"unavailable/bridge.mjs": "// unavailable SDK fixture\n",
		"unavailable/node_modules/@anthropic-ai/claude-agent-sdk/package.json": `{"version":"0.0.0"}`,
	} {
		file := filepath.Join(workspace, name)
		if err = os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(workspace, "agents.yml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	sdk := strings.Replace(dispatchSDKFixture, `JSON.stringify(q.tools)!=='["Read"]'`, `JSON.stringify(q.tools)!=='[]'`, 1)
	if err = os.WriteFile(filepath.Join(workspace, "bridge/bridge.mjs"), []byte(sdk), 0600); err != nil {
		t.Fatal(err)
	}
	phase := map[string]any{}
	var ops plugins.DispatcherOperations
	dispatch := func(root, operation, role, key, identity, pure, run string) (json.RawMessage, error) {
		phase = map[string]any{"operation": operation, "purpose": "configuration", "correlation_key": key, "identity": identity, "pure_identity": pure, "run_id": run}
		if role != "" {
			phase["native_role"] = role
		}
		raw, _ := json.Marshal(phase)
		if err := os.WriteFile(filepath.Join(workspace, "phase.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		return plugins.Dispatch(ctx, python, root, workspace, "scoped-original", "task", json.RawMessage(`{"request":"original"}`), os.Stderr, ops)
	}
	// Cold pure inspection: unchanged source/default yields Codex effort evidence;
	// explicit Claude yields empty-tool policy, with no controller/state/effects.
	for _, tc := range []struct {
		root, role string
		bound      bool
		selected   string
	}{{effort, "", true, "coder"}, {effort, "coder", true, "coder"}, {readonly, "configuration", true, "configuration"}, {effort, "configuration", false, "configuration"}, {readonly, "coder", false, "coder"}, {readonly, "unknown", false, ""}} {
		raw, e := dispatch(tc.root, "pure", tc.role, "cold", "", "", "")
		var p plugins.DispatchPurePlanEvidence
		if e != nil || json.Unmarshal(raw, &p) != nil || p.Bound != tc.bound || p.SelectedRole != tc.selected {
			t.Fatal("cold pure role evidence", string(raw), e)
		}
		if tc.bound && tc.role == "configuration" && (len(p.Occurrences) != 1 || p.Occurrences[0].EffectiveControls == nil || len(p.Occurrences[0].EffectiveControls.NativeTools) != 0 || p.SelectedRuntime != "claude-sdk@0.3.332") {
			t.Fatal("nonempty or borrowed policy", string(raw))
		}
	}
	for _, name := range []string{".agent-workflow", "provider-effects"} {
		if _, e := os.Stat(filepath.Join(workspace, name)); !os.IsNotExist(e) {
			t.Fatal("pure inspection effect", name, e)
		}
	}
	s, client, stop := startSessionController(t, workspace)
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	raw, err := dispatch(readonly, "pure", "configuration", "original", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var pure plugins.DispatchPurePlanEvidence
	if json.Unmarshal(raw, &pure) != nil || !pure.Bound {
		t.Fatal(string(raw))
	}
	raw, err = dispatch(readonly, "inspect", "configuration", "original", "", pure.Identity, "")
	if err != nil {
		t.Fatal(err)
	}
	var plan plugins.DispatchPlanEvidence
	if json.Unmarshal(raw, &plan) != nil || !plan.Bound || plan.SelectedRole != "configuration" || plan.SelectionBinding != "actual-configured-runner" {
		t.Fatal(string(raw))
	}
	start := ops.StartSession
	ops.StartSession = func(ctx context.Context, i plugins.DispatchSessionIntent) (*workflows.DispatchProjection, error) {
		_, e := start(ctx, i)
		if e != nil {
			return nil, e
		}
		return nil, errors.New("lost acknowledgement after actual configured admission")
	}
	if _, err = dispatch(readonly, "start", "configuration", "original", plan.Identity, pure.Identity, ""); err == nil {
		t.Fatal("expected acknowledgement loss")
	}
	ops.StartSession = start
	raw, err = dispatch(readonly, "lookup", "configuration", "original", plan.Identity, pure.Identity, "")
	if err != nil {
		t.Fatal(err)
	}
	var lookup struct {
		Found    bool                         `json:"found"`
		Retained workflows.DispatchProjection `json:"retained"`
	}
	if json.Unmarshal(raw, &lookup) != nil || !lookup.Found || lookup.Retained.Provenance.NativeRole != "configuration" {
		t.Fatal(string(raw))
	}
	run := lookup.Retained.RunID
	awaitDispatcherSessionStatus(t, client, run, workflows.RunStatusSucceeded)
	checkResult := func() {
		raw, e := dispatch(readonly, "result", "configuration", "original", plan.Identity, pure.Identity, run)
		if e != nil {
			t.Fatal(e)
		}
		var result workflows.DispatchSessionResult
		if json.Unmarshal(raw, &result) != nil || !result.Ready || result.SelectedRole != "configuration" || result.Model != "configuration-model" || result.Policy == nil || result.Policy.NativeRole != "configuration" || len(result.Policy.Grant.NativeTools) != 0 || result.Policy.Grant.Mode != "read-only" {
			t.Fatal("selected role/result policy differs", string(raw))
		}
	}
	checkResult()
	for _, role := range []string{"coder", "unknown", ""} {
		for _, operation := range []string{"lookup", "start", "result"} {
			if _, e := dispatch(readonly, operation, role, "original", plan.Identity, pure.Identity, run); e == nil {
				t.Fatal("same-key role changed", operation, role)
			}
		}
	}
	// Even fresh valid evidence for a compatible same-provider alias cannot
	// replace the selected role behind an existing correlation key.
	raw, err = dispatch(readonly, "pure", "configuration_alias", "original", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var aliasPure plugins.DispatchPurePlanEvidence
	if json.Unmarshal(raw, &aliasPure) != nil || !aliasPure.Bound || aliasPure.Identity == pure.Identity || aliasPure.SelectedRole != "configuration_alias" || aliasPure.Occurrences[0].RoleIdentity == pure.Occurrences[0].RoleIdentity {
		t.Fatal("alias role identity collapsed", string(raw))
	}
	raw, err = dispatch(readonly, "inspect", "configuration_alias", "original", "", aliasPure.Identity, "")
	if err != nil {
		t.Fatal(err)
	}
	var aliasPlan plugins.DispatchPlanEvidence
	if json.Unmarshal(raw, &aliasPlan) != nil || !aliasPlan.Bound || aliasPlan.Identity == plan.Identity {
		t.Fatal("alias configured plan collapsed", string(raw))
	}
	if _, err = dispatch(readonly, "start", "configuration_alias", "original", aliasPlan.Identity, aliasPure.Identity, ""); err == nil {
		t.Fatal("same-key compatible alias replaced original")
	}
	// Unavailable role is structurally distinct, but ordinary runtime preflight
	// rejects it before a provider turn. No fallback to the compatible sibling.
	raw, err = dispatch(readonly, "inspect", "unavailable", "unavailable", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var unavailable plugins.DispatchPlanEvidence
	if json.Unmarshal(raw, &unavailable) != nil || !unavailable.Bound {
		t.Fatal(string(raw))
	}
	if _, err = dispatch(readonly, "start", "unavailable", "unavailable", unavailable.Identity, "", ""); err == nil {
		t.Fatal("unavailable runtime admitted")
	}
	stop()
	s, client, stop = startSessionController(t, workspace)
	defer stop()
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	raw, err = dispatch(readonly, "start", "configuration", "original", plan.Identity, pure.Identity, "")
	if err != nil {
		t.Fatal("restart retained selected role", err)
	}
	var retained workflows.DispatchProjection
	if json.Unmarshal(raw, &retained) != nil || retained.RunID != run {
		t.Fatal("restart replaced original", string(raw))
	}
	checkResult()
	// Changing only the relevant role's model invalidates old pure and configured
	// captures; even a fresh inspection cannot reuse the original correlation.
	changed := strings.Replace(cfg, "model: configuration-model", "model: changed-model", 1)
	if err = os.WriteFile(filepath.Join(workspace, "agents.yml"), []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = dispatch(readonly, "start", "configuration", "original", plan.Identity, pure.Identity, ""); err == nil {
		t.Fatal("source drift accepted")
	}
	if _, err = dispatch(readonly, "inspect", "configuration", "fresh", "", "", ""); err == nil {
		t.Fatal("actual controller config drift accepted")
	}
	if err = os.WriteFile(filepath.Join(workspace, "agents.yml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	effects, _ := os.ReadFile(filepath.Join(workspace, "provider-effects"))
	if string(effects) != "effect\n" {
		t.Fatal("duplicate or substituted native dispatch", string(effects))
	}
	workers, e := s.Workers.List(t.Context(), run)
	if e != nil || len(workers) != 1 || workers[0].Role != "configuration" || workers[0].Remaining != 2 {
		t.Fatal("role/budget not retained", workers, e)
	}
	runs, e := s.Store.List(t.Context())
	if e != nil || len(runs) != 1 {
		t.Fatal("rejected selector admitted runs", len(runs), e)
	}
}
