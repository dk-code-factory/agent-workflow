package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

func TestDispatcherPublicWorkflowSelectedCaptureAdmission(t *testing.T) {
	commit, dirty, fingerprint := buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint
	t.Cleanup(func() { buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = commit, dirty, fingerprint })
	buildinfo.Commit, buildinfo.Dirty, buildinfo.SourceFingerprint = strings.Repeat("a", 40), "false", strings.Repeat("b", 64)
	installed := installedSessionPackage(t, "name: fixture-validator\ndescription: Validate configuration\ninstructions: Return typed evidence\n", `on:
  workflow_call:
    inputs:
      supplied_0123456789abcdef0123: {type: skill, required: true}
jobs:
  original_gate:
    steps:
      - uses: input/wait
        with: {prompt: Original gate, evidence-id: original-gate}
  selected:
    needs: original_gate
    steps:
      - id: result
        uses: agent/run
        with:
          agent: validator.yaml
          prompt: Original selected task
          turns: 3
          skill: {input: supplied_0123456789abcdef0123, resources: [note.txt], evidence: {invocation: required}}
          output: {format: json, repair-attempts: 0}
  sibling:
    needs: original_gate
    steps:
      - id: result
        uses: agent/run
        with: {agent: validator.yaml, prompt: Original ordinary sibling, turns: 3, output: {format: json, repair-attempts: 0}}
`)
	descriptor, err := plugins.ReadDescriptor(installed)
	if err != nil {
		t.Fatal(err)
	}
	descriptor.Resources = append(descriptor.Resources, "supplied/")
	encoded, _ := yaml.Marshal(descriptor)
	for name, data := range map[string][]byte{
		"plugin.yaml":              encoded,
		"supplied/review/SKILL.md": []byte("---\nname: captured-review\ndescription: Review captured task\n---\nRead note.txt.\n"),
		"supplied/review/note.txt": []byte("Original captured resource"),
	} {
		p := filepath.Join(installed, name)
		if err = os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	workspace := sessionWorkspace(t)
	configPath := filepath.Join(workspace, "agents.yml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	configuredText := strings.Replace(string(config), "model: configured-model", "model: sonnet", 1)
	configuredText = strings.Replace(configuredText, "tools: [Read, Bash]", "tools: [Read]", 1)
	if err = os.WriteFile(configPath, []byte(configuredText), 0600); err != nil {
		t.Fatal(err)
	}
	s, client, stop := startSessionController(t, workspace)
	defer stop()
	capture, err := plugins.Capture(installed)
	if err != nil {
		t.Fatal(err)
	}
	host, err := capture.DispatcherManifest("task")
	if err != nil {
		t.Fatal(err)
	}
	intent := plugins.DispatchWorkflowIntent{Intent: plugins.DispatchIntent{
		Scope:       plugins.DispatchScope{Version: 1, RequestID: "selected-whole-original", RequestDigest: strings.Repeat("c", 64), Skill: "task", Workspace: workspace, OriginalRoot: installed, OriginalDigest: capture.Digest(), HostDigest: host.Digest()},
		DerivedRoot: installed, DerivedDigest: capture.Digest(), Inputs: map[string]any{"supplied_0123456789abcdef0123": map[string]any{"directory": filepath.Join(installed, "supplied/review")}},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pure, err := plugins.InspectDispatchPlanPure(ctx, intent.BoundIntent())
	if err != nil || !pure.Bound || pure.Identity == "" {
		t.Fatal("public pure selected capture", pure, err)
	}
	intent.ExpectedPureIdentity = pure.Identity
	var configured plugins.DispatchPlanEvidence
	if err = client.Call(ctx, "POST", "/dispatcher/inspect-workflow", intent, &configured); err != nil || !configured.Bound || configured.Identity == "" {
		t.Fatal("public configured selected capture", configured, err)
	}
	intent.ExpectedIdentity = configured.Identity
	var admitted workflows.DispatchProjection
	if err = client.Call(ctx, "POST", "/dispatcher/start-workflow", intent, &admitted); err != nil || admitted.RunID == "" {
		t.Fatal("public selected workflow admission", admitted, err)
	}
	bound, err := s.Store.DispatchSessionExecution(ctx, intent.BoundIntent().Provenance().AdmissionRequestID(), intent.ExpectedIdentity)
	if err != nil {
		t.Fatal(err)
	}
	record := bound.Capture.Record()
	if len(record.Selection.Skills) != 1 || record.Selection.Skills[0].Input != "supplied_0123456789abcdef0123" || record.Selection.Skills[0].Prefix != "supplied/review" {
		t.Fatal("public admission lost independently captured skill source", record.Selection.Skills)
	}
	// The original gate deliberately prevents any provider execution. This
	// qualifies public inspection/admission, not a native task result oracle.
	if _, err = os.Stat(filepath.Join(workspace, "provider-effects")); !os.IsNotExist(err) {
		t.Fatal("admission crossed the original gate", err)
	}
	raw, _ := json.Marshal(configured)
	if strings.Contains(string(raw), installed) || strings.Contains(string(raw), "Original captured resource") {
		t.Fatal("public selected plan exposed source")
	}
}
