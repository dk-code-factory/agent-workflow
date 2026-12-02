package controller

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const installedEntryDispatcher = `import json
from pathlib import Path
def dispatch(context,engine):
    scope=context['scope']
    data=json.loads((Path(scope['workspace'])/'entry-phase.json').read_text())
    identity=engine.package_identity(root=scope['original_root'])
    intent={'scope':dict(scope),'derived_root':data.get('derived_root',scope['original_root']),'derived_digest':data.get('derived_digest',identity['digest']),'inputs':data.get('inputs',{}),'secret_refs':data.get('secret_refs',{'github_token':'DISPATCH_FIXTURE_TOKEN'})}
    if data.get('foreign'):intent['scope']['skill']='dk-pr-fix'
    entry={'intent':intent,'entry':data.get('entry','dk-pr-fix')}
    if 'native_role' in data:entry['native_role']=data['native_role']
    if 'expected_identity' in data:entry['expected_identity']=data['expected_identity']
    return engine.inspect_entry_plan_pure_v1(entry=entry)
`

// extractCrossEntryPackage verifies the complete public manifest before using a
// bounded regular-file-only archive in an owned temporary directory.
func extractCrossEntryPackage(t *testing.T) string {
	t.Helper()
	fixture := filepath.Join("testdata", "cross-entry")
	var manifest struct {
		Commit        string `json:"commit"`
		ArchiveSHA256 string `json:"archive_sha256"`
		Files         map[string]struct {
			SHA256 string `json:"sha256"`
			Bytes  uint64 `json:"bytes"`
			Mode   string `json:"mode"`
		} `json:"files"`
	}
	if json.Unmarshal(mustReadDispatcherFile(t, filepath.Join(fixture, "manifest.json")), &manifest) != nil || manifest.Commit != "574bab6acc6e23e0421b6544a43e37b4eeec4995" || len(manifest.Files) != 121 {
		t.Fatal("invalid pinned CF fixture manifest")
	}
	archive := filepath.Join(fixture, "cf-package.zip")
	sum := sha256.Sum256(mustReadDispatcherFile(t, archive))
	if hex.EncodeToString(sum[:]) != manifest.ArchiveSHA256 {
		t.Fatal("CF fixture archive identity differs")
	}
	z, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	root, total, seen := t.TempDir(), uint64(0), map[string]bool{}
	for _, f := range z.File {
		meta, ok := manifest.Files[f.Name]
		if !ok || seen[f.Name] || path.Clean(f.Name) != f.Name || strings.ContainsAny(f.Name, "\\\x00") || strings.HasPrefix(f.Name, "../") || path.IsAbs(f.Name) || !f.Mode().IsRegular() || f.UncompressedSize64 != meta.Bytes || meta.Bytes > 2<<20 || total+meta.Bytes > 4<<20 {
			t.Fatal("unsafe CF fixture member", f.Name)
		}
		seen[f.Name], total = true, total+meta.Bytes
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(io.LimitReader(r, int64(meta.Bytes)+1))
		closeErr := r.Close()
		sum := sha256.Sum256(raw)
		if err != nil || closeErr != nil || uint64(len(raw)) != meta.Bytes || hex.EncodeToString(sum[:]) != meta.SHA256 || meta.Mode != "100644" && meta.Mode != "100755" {
			t.Fatal("CF fixture source identity differs", f.Name, err, closeErr)
		}
		mode := os.FileMode(0644)
		if meta.Mode == "100755" {
			mode = 0755
		}
		name := filepath.Join(root, filepath.FromSlash(f.Name))
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, raw, mode); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != len(manifest.Files) {
		t.Fatal("incomplete CF fixture")
	}
	return root
}

func installedEntryPackage(t *testing.T, target string) string {
	t.Helper()
	source := extractCrossEntryPackage(t)
	d, err := plugins.ReadDescriptor(source)
	if err != nil || len(d.Skills) != 29 {
		t.Fatal("invalid full original catalog", err)
	}
	// Test-only adaptation: retain every binding and all workflow/dependency
	// bytes; update the exact engine pin and attach this scripted host boundary.
	d.EngineVersion = buildinfo.Version
	for n := range d.Skills {
		if d.Skills[n].Name == "dk-config" || d.Skills[n].Name == "dk-preferences" {
			d.Skills[n].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
		}
	}
	raw, _ := yaml.Marshal(d)
	if err := os.WriteFile(filepath.Join(source, "plugin.yaml"), raw, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source, "host"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "host/main.py"), []byte(installedEntryDispatcher), 0644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "built")
	if _, err := plugins.Build(source, out, []string{target}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(out, "cf-workflows", "plugins", "cf-workflows")
}

// Required, non-skipped installed-dispatcher regression. The original complete
// CF catalog and actual main graph are inspected without manufacturing a PR or
// a staged runtime request. This is deterministic structural evidence only.
func TestDispatcherInstalledCrossEntryPureEvidence(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"codex", "claude"} {
		for _, skill := range []string{"dk-config", "dk-preferences"} {
			t.Run(host+"/"+skill, func(t *testing.T) {
				root := installedEntryPackage(t, host)
				// Match the consumer's supported private deployment projection:
				// remove only the unused bundled agents.yml template/resource.
				// Original installation, catalog bindings and graph stay exact.
				derivedRoot := filepath.Join(t.TempDir(), "derived")
				if err := os.CopyFS(derivedRoot, os.DirFS(root)); err != nil {
					t.Fatal(err)
				}
				d, err := plugins.ReadDescriptor(derivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				resources := []string{}
				for _, ref := range d.Resources {
					if ref != "agents.yml" {
						resources = append(resources, ref)
					}
				}
				d.Resources = resources
				derivedDescriptor, _ := yaml.Marshal(d)
				if err := os.WriteFile(filepath.Join(derivedRoot, "plugin.yaml"), derivedDescriptor, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(derivedRoot, "agents.yml")); err != nil {
					t.Fatal(err)
				}
				derived, err := plugins.Capture(derivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				workspace := sessionWorkspace(t)
				tools, marker := t.TempDir(), filepath.Join(t.TempDir(), "unexpected-effect")
				for _, name := range []string{"probe", "codex", "claude", "gh", "docker", "curl"} {
					if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\necho called >> '"+marker+"'\nexit 91\n"), 0755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", tools)
				configPath := filepath.Join(workspace, "agents.yml")
				config := string(mustReadDispatcherFile(t, configPath)) + "  compatible:\n    provider: codex-app-server\n    model: gpt-5.4\n    authentication: {mode: native}\n"
				config = strings.ReplaceAll(config, "    model:", "    command: '"+filepath.Join(tools, "probe")+"'\n    model:")
				if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
				before, err := plugins.Capture(root)
				if err != nil {
					t.Fatal(err)
				}
				ensures := 0
				ops := DispatcherSessionOperations(filepath.Join(workspace, ".agent-workflow"), workspace, func(context.Context) error { ensures++; return errors.New("cross-entry must stay cold") })
				request := json.RawMessage(`{"repository":"repository-only-private-request"}`)
				call := func(phase map[string]any) (json.RawMessage, error) {
					t.Helper()
					if phase == nil {
						phase = map[string]any{}
					}
					phase["derived_root"], phase["derived_digest"] = derivedRoot, derived.Digest()
					raw, _ := json.Marshal(phase)
					if err := os.WriteFile(filepath.Join(workspace, "entry-phase.json"), raw, 0600); err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					return plugins.Dispatch(ctx, python, root, workspace, "original-repository-request", skill, request, os.Stderr, ops)
				}
				inspect := func(phase map[string]any) plugins.DispatchEntryPlanEvidence {
					t.Helper()
					raw, err := call(phase)
					if err != nil {
						t.Fatal(err)
					}
					var p plugins.DispatchEntryPlanEvidence
					if json.Unmarshal(raw, &p) != nil || p.Version != 1 || p.Kind != "dispatcher-entry-plan-pure-v1" || p.CallerSkill != skill || p.Entry != "dk-pr-fix" || p.Status != "unsupported" || len(p.Identity) != 64 || p.Plan == nil || p.Plan.Admitted || p.Plan.Bound || p.Plan.Identity != "" || p.Plan.ExecutionAuthority != "none" || !strings.Contains(string(raw), "unresolved_workflow_inputs") {
						t.Fatal("repository-only request invented execution readiness", string(raw))
					}
					for _, value := range []string{root, workspace, "DISPATCH_FIXTURE_TOKEN", "repository-only-private-request", "requests/"} {
						if strings.Contains(string(raw), value) {
							t.Fatal("private data or fabricated runtime request escaped", value)
						}
					}
					return p
				}
				baseline := inspect(nil)
				if baseline.Plan.SelectedRole != "native" {
					t.Fatal("default configured role was lost", baseline)
				}
				if same := inspect(map[string]any{"expected_identity": baseline.Identity}); same.Identity != baseline.Identity {
					t.Fatal("exact recapture changed identity")
				}
				explicit := inspect(map[string]any{"native_role": "compatible"})
				if explicit.Plan.SelectedRole != "compatible" || explicit.Identity == baseline.Identity {
					t.Fatal("explicit compatible configured role was lost")
				}
				for _, phase := range []map[string]any{{"entry": "workflows/main.yml"}, {"entry": "../dk-pr-fix"}, {"entry": "foreign:dk-pr-fix"}, {"entry": "absent"}, {"foreign": true}, {"native_role": "missing", "expected_identity": baseline.Identity}, {"native_role": "compatible", "expected_identity": baseline.Identity}, {"inputs": map[string]any{"request": map[string]any{"invalid": true}}, "expected_identity": baseline.Identity}, {"expected_identity": strings.Repeat("a", 64)}} {
					if _, err := call(phase); err == nil {
						t.Fatal("target/scope/input/role/identity drift accepted", phase)
					}
				}
				// Reference declarations are bound without reading credential values.
				if _, err := call(map[string]any{"secret_refs": map[string]string{"github_token": "ANOTHER_TOKEN_REFERENCE"}, "expected_identity": baseline.Identity}); err == nil {
					t.Fatal("changed secret reference escaped exact proof binding")
				}
				mainPath := filepath.Join(derivedRoot, "workflows/main.yml")
				mainBytes := mustReadDispatcherFile(t, mainPath)
				if err := os.WriteFile(mainPath, append(append([]byte{}, mainBytes...), '\n'), 0644); err != nil {
					t.Fatal(err)
				}
				if _, err := call(nil); err == nil {
					t.Fatal("stale target package digest accepted")
				}
				derived, err = plugins.Capture(derivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := call(map[string]any{"expected_identity": baseline.Identity}); err == nil {
					t.Fatal("freshly captured target code drift escaped proof comparison")
				}
				if _, err := call(nil); err == nil {
					t.Fatal("fresh target substitution accepted without an expected proof")
				}
				if err := os.WriteFile(mainPath, mainBytes, 0644); err != nil {
					t.Fatal(err)
				}
				derived, err = plugins.Capture(derivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"workflows/agents/leaf.yaml", "workflows/helpers/action.py"} {
					file := filepath.Join(derivedRoot, name)
					originalBytes := mustReadDispatcherFile(t, file)
					info, err := os.Stat(file)
					if err != nil {
						t.Fatal(err)
					}
					for _, change := range []string{"content", "mode"} {
						if change == "content" {
							err = os.WriteFile(file, append(append([]byte{}, originalBytes...), []byte("\n# substituted target dependency\n")...), info.Mode().Perm())
						} else {
							err = os.Chmod(file, info.Mode().Perm()^0100)
						}
						if err != nil {
							t.Fatal(err)
						}
						derived, err = plugins.Capture(derivedRoot)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := call(nil); err == nil {
							t.Fatal("fresh native/helper target dependency replacement accepted", name, change)
						}
						if err := os.WriteFile(file, originalBytes, info.Mode().Perm()); err != nil {
							t.Fatal(err)
						}
						if err := os.Chmod(file, info.Mode().Perm()); err != nil {
							t.Fatal(err)
						}
					}
				}
				derived, err = plugins.Capture(derivedRoot)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(configPath, []byte(strings.Replace(config, "configured-model", "changed-model", 1)), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := call(map[string]any{"expected_identity": baseline.Identity}); err == nil {
					t.Fatal("configuration drift accepted")
				}
				if changed := inspect(nil); changed.Identity == baseline.Identity {
					t.Fatal("configuration drift did not invalidate evidence")
				}
				testEntryPureProofDomain(t, host, workspace)
				after, err := plugins.Capture(root)
				if err != nil || !reflect.DeepEqual(before.Manifest(), after.Manifest()) || ensures != 0 {
					t.Fatal("inspection changed package or started controller", err, ensures)
				}
				for _, name := range []string{".agent-workflow", "provider-effects"} {
					if _, err := os.Lstat(filepath.Join(workspace, name)); !os.IsNotExist(err) {
						t.Fatal("cross-entry inspection caused effects", name, err)
					}
				}
				if _, err := os.Lstat(marker); !os.IsNotExist(err) {
					t.Fatal("cross-entry inspection launched a configured command or helper", err)
				}
			})
		}
	}
}

// A separate bounded leaf exercises successful and pending structural reports;
// the actual CF main graph above remains unchanged and honestly unsupported.
func testEntryPureProofDomain(t *testing.T, host, workspace string) {
	t.Helper()
	for _, variant := range []string{"accepted", "pending"} {
		root := installedPurePackage(t, host, "configure-explain.yml", variant)
		session := pureSession(t, root, workspace)
		i := plugins.DispatchEntryPlanIntent{Intent: session.Intent, Entry: "task"}
		p, err := plugins.InspectDispatchEntryPlanPure(t.Context(), i)
		if err != nil || p == nil || len(p.Identity) != 64 || p.Plan == nil || p.Plan.Identity != "" || p.Plan.ExecutionAuthority != "none" {
			t.Fatal("missing structural-only proof", p, err)
		}
		if variant == "accepted" && (p.Status != "structurally_admitted" || !p.Plan.Admitted) || variant == "pending" && (p.Status != "pending" || !p.Plan.Pending || p.Plan.Admitted) {
			t.Fatal("structural admitted/pending separation lost", p)
		}
		i.ExpectedIdentity = p.Identity
		if same, err := plugins.InspectDispatchEntryPlanPure(t.Context(), i); err != nil || same.Identity != p.Identity {
			t.Fatal("cold proof could not be recaptured", err)
		}
		request, _, err := plugins.CaptureDispatchPlan(t.Context(), session)
		if err != nil {
			t.Fatal(err)
		}
		report := clirunner.InspectPlan(t.Context(), request)
		if !report.Bound || report.Identity == "" || report.Identity == p.Identity {
			t.Fatal("cross-entry proof borrowed legacy structural identity", p, report)
		}
		session.ExpectedPureIdentity = p.Identity
		if plugins.CompareDispatchPureIdentity(session, report) == nil {
			t.Fatal("cross-entry proof promoted to legacy execution pure binding")
		}
		ensures := 0
		ops := DispatcherSessionOperations(filepath.Join(workspace, ".agent-workflow"), workspace, func(context.Context) error { ensures++; return errors.New("proof cannot ensure controller") })
		if _, err := ops.InspectPlan(t.Context(), session); err == nil || !strings.Contains(err.Error(), "pure plan identity differs") || ensures != 0 {
			t.Fatal("inspection proof reached controller startup", err, ensures)
		}
		session.ExpectedPureIdentity = ""
		session.ExpectedIdentity = p.Identity
		cfg, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
		if err != nil {
			t.Fatal(err)
		}
		server := &Server{Executor: &workflows.Executor{WorkspaceDir: workspace, Agents: &clirunner.Runner{Config: cfg, Workspace: workspace}}}
		if _, _, _, err := server.captureDispatcherPlan(t.Context(), session); err == nil {
			t.Fatal("cross-entry proof promoted to configured execution binding")
		}
	}
}
