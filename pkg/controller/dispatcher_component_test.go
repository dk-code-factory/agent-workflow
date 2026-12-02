package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"gopkg.in/yaml.v3"
)

const installedComponentDispatcher = `import json
from pathlib import Path
def dispatch(context,engine):
    scope=context['scope']
    data=json.loads((Path(scope['workspace'])/'component-phase.json').read_text())
    intent={'scope':dict(scope),'derived_root':data.pop('derived_root'),'derived_digest':data.pop('derived_digest'),'inputs':{},'secret_refs':{'github_token':'DISPATCH_FIXTURE_TOKEN'}}
    if data.pop('foreign',False):intent['scope']['request_id']='foreign-component'
    component={'intent':intent,**data}
    return engine.inspect_component_controls_v1(component=component)
`

func installedComponentPackage(t *testing.T, target string) string {
	t.Helper()
	source := extractCrossEntryPackage(t)
	d, err := plugins.ReadDescriptor(source)
	if err != nil {
		t.Fatal(err)
	}
	d.EngineVersion = buildinfo.Version
	for n := range d.Skills {
		if d.Skills[n].Name == "dk-pr-fix" {
			d.Skills[n].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/component.py"}
		}
	}
	if err := os.MkdirAll(filepath.Join(source, "host"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "host/component.py"), []byte(installedComponentDispatcher), 0644); err != nil {
		t.Fatal(err)
	}
	raw, _ := yaml.Marshal(d)
	if err := os.WriteFile(filepath.Join(source, "plugin.yaml"), raw, 0644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "built")
	if _, err := plugins.Build(source, out, []string{target}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(out, "cf-workflows", "plugins", "cf-workflows")
}

// Apply the original archive's complete declarative recipe with the unchanged
// pinned CF interpreter. The fixture never authors a replacement native graph.
func specializeInstalledComponent(t *testing.T, python, root string) (string, string) {
	t.Helper()
	var recipe map[string]any
	if err := yaml.Unmarshal(mustReadDispatcherFile(t, filepath.Join(root, "skill-specialization.yaml")), &recipe); err != nil {
		t.Fatal(err)
	}
	documents := map[string]any{}
	for _, raw := range recipe["forwarding"].([]any) {
		name := raw.(map[string]any)["document"].(string)
		var doc map[string]any
		if err := yaml.Unmarshal(mustReadDispatcherFile(t, filepath.Join(root, name)), &doc); err != nil {
			t.Fatal(err)
		}
		documents[name] = doc
	}
	id, input, job, role := "task-component-skill", "supplied_fixture", "initial_fixture", "agents/supplied-fixture.yaml"
	selection := map[string]any{"input": input, "arguments": "Review ${{ inputs.task_input.assignment }}", "resources": []string{"note.txt"}, "evidence": map[string]any{"invocation": "required"}}
	values := map[string]any{"occurrences": []any{map[string]any{"id": id, "job": job, "definition": "reviewer", "role": role, "binding": strings.Repeat("c", 64), "selection": selection}}, "inputs": []any{map[string]any{"name": input}}}
	payload, _ := json.Marshal(map[string]any{"documents": documents, "recipe": recipe, "values": values, "role_values": map[string]any{"definition": "reviewer", "model": "claude-sonnet-4-6"}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "testdata/component-controls/materialize.py")
	cmd.WaitDelay = 3 * time.Second
	cmd.Stdin = bytes.NewReader(payload)
	output, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatal(err, string(exit.Stderr))
		}
		t.Fatal(err)
	}
	repeated := exec.CommandContext(ctx, python, "testdata/component-controls/materialize.py")
	repeated.WaitDelay = 3 * time.Second
	repeated.Stdin = bytes.NewReader(payload)
	if again, err := repeated.Output(); err != nil || !bytes.Equal(output, again) {
		t.Fatal("original full recipe materialization is not deterministic", err)
	}
	var materialized struct {
		Documents map[string]any `json:"documents"`
		Role      map[string]any `json:"role"`
	}
	if err := json.Unmarshal(output, &materialized); err != nil || len(materialized.Documents) != len(documents) {
		t.Fatal("full recipe materialization missing documents", err, len(materialized.Documents), len(documents))
	}
	for name, doc := range materialized.Documents {
		raw, _ := yaml.Marshal(doc)
		if err := os.WriteFile(filepath.Join(root, name), raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	roleBytes, _ := yaml.Marshal(materialized.Role)
	if err := os.WriteFile(filepath.Join(root, "workflows", role), roleBytes, 0644); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(root, "skill-inputs", input)
	if err := os.MkdirAll(prefix, 0755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"SKILL.md": "---\nname: component-review\ndescription: Review one component fixture\n---\nUse note.txt.\n", "note.txt": "COMPONENT_PRIVATE_RESOURCE\n"} {
		if err := os.WriteFile(filepath.Join(prefix, name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	d, err := plugins.ReadDescriptor(root)
	if err != nil {
		t.Fatal(err)
	}
	d.Resources = append(d.Resources, "skill-inputs/")
	raw, _ := yaml.Marshal(d)
	if err := os.WriteFile(filepath.Join(root, "plugin.yaml"), raw, 0644); err != nil {
		t.Fatal(err)
	}
	return job, input
}

func TestDispatcherInstalledComponentControlsEvidence(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	verify := exec.CommandContext(t.Context(), python, "testdata/component-controls/sync_materializer.py", "--check")
	if output, err := verify.CombinedOutput(); err != nil {
		t.Fatal("pinned interpreter integrity", err, string(output))
	}
	for _, host := range []string{"codex", "claude"} {
		for _, selectedSkill := range []bool{false, true} {
			variant := "ordinary"
			if selectedSkill {
				variant = "skill"
			}
			t.Run(host+"/"+variant, func(t *testing.T) {
				original := installedComponentPackage(t, host)
				derived := filepath.Join(t.TempDir(), "derived component with spaces")
				if err := os.CopyFS(derived, os.DirFS(original)); err != nil {
					t.Fatal(err)
				}
				d, err := plugins.ReadDescriptor(derived)
				if err != nil || len(d.Skills) != 29 {
					t.Fatal("complete catalog missing", err)
				}
				resources := []string{}
				for _, ref := range d.Resources {
					if ref != "agents.yml" {
						resources = append(resources, ref)
					}
				}
				d.Resources = resources
				raw, _ := yaml.Marshal(d)
				if err := os.WriteFile(filepath.Join(derived, "plugin.yaml"), raw, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(derived, "agents.yml")); err != nil {
					t.Fatal(err)
				}
				job, input := "initial", ""
				if selectedSkill {
					job, input = specializeInstalledComponent(t, python, derived)
				}
				workspace := sessionWorkspace(t)
				tools := t.TempDir()
				marker := filepath.Join(tools, "called")
				for _, name := range []string{"probe", "node", "codex", "claude", "gh", "docker", "curl"} {
					if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\necho called >> '"+marker+"'\nexit 91\n"), 0700); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", tools)
				configPath := filepath.Join(workspace, "agents.yml")
				config := strings.Replace(string(mustReadDispatcherFile(t, configPath)), "tools: [Read, Bash]", "tools: [Read]", 1) + "  codex:\n    provider: codex-app-server\n    model: gpt-5.4\n    authentication: {mode: native, credential-file: credential-reference-never-opened}\n"
				config = strings.Replace(config, "    model:", "    command: "+filepath.Join(tools, "probe")+"\n    model:", 1)
				if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
				capture, err := plugins.Capture(derived)
				if err != nil {
					t.Fatal(err)
				}
				fileSHA := func(root string) string {
					sum := sha256.Sum256(mustReadDispatcherFile(t, filepath.Join(root, "workflows/native.yml")))
					return hex.EncodeToString(sum[:])
				}
				inputs := map[string]any{"mode": "initial", "definition": "reviewer", "turns": 3, "task_input": map[string]any{"task": map[string]any{"id": "task-component-skill"}, "assignment": "COMPONENT_PRIVATE_ARGUMENTS"}}
				if selectedSkill {
					inputs[input] = map[string]any{"directory": filepath.Join(derived, "skill-inputs", input)}
				}
				phase := map[string]any{"derived_root": derived, "derived_digest": capture.Digest(), "component": "workflows/native.yml", "job": job, "step": 1, "inputs_classification": "nonsecret", "inputs": inputs, "original_component_file_sha256": fileSHA(original), "derived_component_file_sha256": fileSHA(derived)}
				if !selectedSkill {
					phase["native_role"] = "codex"
				}
				ensures := 0
				ops := DispatcherSessionOperations(filepath.Join(workspace, ".agent-workflow"), workspace, func(context.Context) error { ensures++; return errors.New("component inspection must stay cold") })
				call := func() (json.RawMessage, error) {
					t.Helper()
					raw, _ := json.Marshal(phase)
					if err := os.WriteFile(filepath.Join(workspace, "component-phase.json"), raw, 0600); err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					return plugins.Dispatch(ctx, python, original, workspace, "component-request", "dk-pr-fix", json.RawMessage(`{"repository":"COMPONENT_PRIVATE_REQUEST"}`), os.Stderr, ops)
				}
				inspect := func() plugins.DispatchComponentEvidence {
					t.Helper()
					raw, err := call()
					if err != nil {
						t.Fatal(err)
					}
					var p plugins.DispatchComponentEvidence
					if json.Unmarshal(raw, &p) != nil {
						t.Fatal("invalid component evidence", string(raw))
					}
					for _, private := range []string{original, derived, workspace, "COMPONENT_PRIVATE_ARGUMENTS", "COMPONENT_PRIVATE_REQUEST", "COMPONENT_PRIVATE_RESOURCE", "DISPATCH_FIXTURE_TOKEN", "credential-reference-never-opened"} {
						if strings.Contains(string(raw), private) {
							t.Fatal("private material escaped", private)
						}
					}
					return p
				}
				originalCapture, err := plugins.Capture(original)
				if err != nil {
					t.Fatal(err)
				}
				hostManifest, err := originalCapture.DispatcherManifest("dk-pr-fix")
				if err != nil {
					t.Fatal(err)
				}
				originalRequest := json.RawMessage(`{"repository":"COMPONENT_PRIVATE_REQUEST"}`)
				requestHash := sha256.Sum256(originalRequest)
				check := plugins.DispatchIntent{Scope: plugins.DispatchScope{Version: 1, RequestID: "component-request", RequestDigest: hex.EncodeToString(requestHash[:]), Skill: "dk-pr-fix", Workspace: workspace, OriginalRoot: original, OriginalDigest: originalCapture.Digest(), HostDigest: hostManifest.Digest()}, DerivedRoot: derived, DerivedDigest: capture.Digest(), Inputs: map[string]any{}, SecretRefs: map[string]string{"github_token": "DISPATCH_FIXTURE_TOKEN"}}
				if _, err := plugins.CaptureDispatchAdmission(check); err != nil {
					for _, tree := range []string{original, derived} {
						cp, e := plugins.Capture(tree)
						if e != nil {
							t.Fatal(e)
						}
						m, e := cp.DispatcherManifest("dk-pr-fix")
						if e != nil {
							t.Fatal(e)
						}
						t.Logf("tree %s actual=%+v record=%s", tree, m, string(mustReadDispatcherFile(t, filepath.Join(tree, plugins.DispatcherRecordPath("dk-pr-fix")))))
					}
					t.Fatal("fixture capture preflight", err)
				}
				baseline := inspect()
				if baseline.Status != "controls_admitted" || baseline.Scoped == nil || baseline.ExecutionAuthority != "none" || baseline.TaskPayload != "not_validated" || baseline.EffectiveControls.Turns != 3 || baseline.Provenance.OriginalPackageDigest == baseline.Provenance.DerivedPackageDigest {
					t.Fatalf("actual captured component was not admitted: %#v", baseline)
				}
				if selectedSkill && baseline.Scoped.SkillStatus != "admitted" {
					t.Fatal("specialized selected skill lost", baseline)
				}
				if (baseline.Provenance.OriginalComponentFileSHA256 == baseline.Provenance.DerivedComponentFileSHA256) == selectedSkill || (baseline.Provenance.OriginalClosureDigest == baseline.Provenance.DerivedClosureDigest) == selectedSkill {
					t.Fatal("original/derived component source identities were conflated", baseline.Provenance)
				}
				phase["expected_identity"] = baseline.Identity
				if again := inspect(); again.Identity != baseline.Identity {
					t.Fatal("component recapture changed identity")
				}
				delete(phase, "expected_identity")
				inputs["turns"] = 4
				if changed := inspect(); changed.Scoped == nil || changed.Scoped.Identity == baseline.Scoped.Identity {
					t.Fatal("relevant turns did not invalidate", changed)
				}
				inputs["turns"] = 3
				inputs["definition"] = "unknown-component-definition"
				if held := inspect(); held.Status == "controls_admitted" || held.Scoped != nil {
					t.Fatal("unknown actual catalog definition gained a key", held)
				}
				inputs["definition"] = "reviewer"
				if selectedSkill {
					delete(inputs["task_input"].(map[string]any), "assignment")
				} else {
					inputs["mode"] = "retry"
				}
				if held := inspect(); held.Status == "controls_admitted" || held.Scoped != nil {
					t.Fatal("unavailable skill argument/inactive selection gained a key", held)
				}
				phase["foreign"] = true
				if _, err := call(); err == nil {
					t.Fatal("foreign scope admitted")
				}
				delete(phase, "foreign")
				phase["derived_digest"] = strings.Repeat("f", 64)
				if _, err := call(); err == nil {
					t.Fatal("wrong independently expected derivative admitted")
				}
				phase["derived_digest"] = capture.Digest()
				for _, challenge := range []string{"file-hash", "inline-yaml", "foreign-component", "catalog", "mode-drift"} {
					var restore func()
					switch challenge {
					case "file-hash":
						phase["derived_component_file_sha256"] = strings.Repeat("e", 64)
						restore = func() { phase["derived_component_file_sha256"] = fileSHA(derived) }
					case "inline-yaml":
						phase["yaml"] = "jobs: {}"
						restore = func() { delete(phase, "yaml") }
					case "foreign-component":
						phase["component"] = "workflows/configure-explain.yml"
						restore = func() { phase["component"] = "workflows/native.yml" }
					case "mode-drift":
						name := filepath.Join(derived, "workflows/native.yml")
						if err := os.Chmod(name, 0755); err != nil {
							t.Fatal(err)
						}
						restore = func() {
							if err := os.Chmod(name, 0644); err != nil {
								t.Fatal(err)
							}
						}
					case "catalog":
						name := filepath.Join(derived, "plugin.yaml")
						before := mustReadDispatcherFile(t, name)
						d, err := plugins.ReadDescriptor(derived)
						if err != nil {
							t.Fatal(err)
						}
						d.Skills[0].Workflow = "workflows/native.yml"
						raw, _ := yaml.Marshal(d)
						if err := os.WriteFile(name, raw, 0644); err != nil {
							t.Fatal(err)
						}
						changed, err := plugins.Capture(derived)
						if err != nil {
							t.Fatal(err)
						}
						phase["derived_digest"] = changed.Digest()
						restore = func() {
							if err := os.WriteFile(name, before, 0644); err != nil {
								t.Fatal(err)
							}
							phase["derived_digest"] = capture.Digest()
						}
					}
					if _, err := call(); err == nil {
						t.Fatal("actual captured source challenge admitted", challenge)
					}
					restore()
				}
				if ensures != 0 {
					t.Fatal("cold inspection invoked controller")
				}
				for _, effect := range []string{marker, filepath.Join(workspace, "provider-effects")} {
					if _, err := os.Stat(effect); !os.IsNotExist(err) {
						t.Fatal("cold inspection executed a configured command/provider", effect, err)
					}
				}
				if _, err := os.Stat(filepath.Join(workspace, ".agent-workflow")); !os.IsNotExist(err) {
					t.Fatal("cold inspection created state", err)
				}
				intent := plugins.DispatchWorkflowIntent{Intent: plugins.DispatchIntent{Scope: plugins.DispatchScope{Version: 1, RequestID: "component-request", Skill: "dk-pr-fix", Workspace: workspace, OriginalRoot: original, OriginalDigest: baseline.Provenance.OriginalPackageDigest, HostDigest: baseline.Provenance.HostDigest, RequestDigest: baseline.Provenance.RequestDigest}, DerivedRoot: derived, DerivedDigest: capture.Digest(), SecretRefs: map[string]string{"github_token": "DISPATCH_FIXTURE_TOKEN"}}, ExpectedPureIdentity: baseline.Identity}.BoundIntent()
				request, _, err := plugins.CaptureDispatchPlan(t.Context(), intent)
				if err != nil {
					t.Fatal(err)
				}
				legacy := clirunner.InspectPlan(t.Context(), request)
				if err := plugins.CompareDispatchPureIdentity(intent, legacy); err == nil {
					t.Fatal("component proof satisfied execution comparison")
				}
				for _, proof := range []string{baseline.Identity, baseline.Scoped.Identity} {
					for _, purpose := range []string{"workflow", "validation"} {
						start := intent
						start.ExpectedIdentity, start.ExpectedPureIdentity = proof, proof
						if purpose != "workflow" {
							start.Purpose, start.CorrelationKey = purpose, "component-proof"
							start.ResultWorkflow, start.ResultJob, start.ResultStep = "workflows/native.yml", job, "task"
						}
						if _, err := ops.StartSession(t.Context(), start); err == nil {
							t.Fatal("component proof started a bound workflow/session", purpose)
						}
					}
				}
				if ensures != 0 {
					t.Fatal("component proof reached controller startup")
				}
			})
		}
	}
}
