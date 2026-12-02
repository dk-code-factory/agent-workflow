package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const installedPureDispatcher = `def dispatch(context,engine):
    data,scope=context['request'],context['scope']
    identity=engine.package_identity(root=scope['original_root'])
    session={'intent':{'scope':scope,'derived_root':scope['original_root'],'derived_digest':identity['digest'],'inputs':data['inputs']},'correlation_key':'pure-leaf','purpose':'validation','result_workflow':'workflows/main.yml','result_job':'explain','result_step':'session'}
    if data.get('pure_identity'): session['expected_pure_identity']=data['pure_identity']
    if data.get('identity'): session['expected_identity']=data['identity']
    if data.get('operation')=='configured': return engine.inspect_plan(session=session)
    if data.get('operation')=='start': return engine.start_session(session=session)
    return engine.inspect_plan_pure_v1(session=session)
`

func installedPurePackage(t *testing.T, target, entry, variant string) string {
	t.Helper()
	source := t.TempDir()
	leaf := filepath.Join("..", "clirunner", "testdata", "captured-consumer")
	workflow := string(mustReadDispatcherFile(t, filepath.Join(leaf, entry)))
	if variant == "pending" || variant == "reuse-pending" {
		workflow = strings.Replace(workflow, "model: ${{ inputs.model }}", "model: ${{ steps.previous.outputs.model }}", 1)
	}
	writePackage(t, source, "dispatch-pure", "pure", workflow)
	d, err := plugins.ReadDescriptor(source)
	if err != nil {
		t.Fatal(err)
	}
	d.Skills[0].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
	raw, err := yaml.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := installedPureDispatcher
	if variant == "reuse" || variant == "reuse-pending" {
		dispatcher = installedReuseDispatcher
	}
	files := map[string][]byte{"plugin.yaml": raw, "host/main.py": []byte(dispatcher)}
	for _, name := range []string{"agents/configuration.yaml", "validator/configuration-validator.yaml"} {
		files["workflows/"+name] = mustReadDispatcherFile(t, filepath.Join(leaf, name))
	}
	if variant == "rejected" {
		files["workflows/agents/configuration.yaml"] = append(files["workflows/agents/configuration.yaml"], []byte("reasoning-effort: high\n")...)
	}
	for name, data := range files {
		dest := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "built")
	if _, err := plugins.Build(source, out, []string{target}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "relocated installed package with spaces")
	if err := os.Rename(filepath.Join(out, "dispatch-pure", "plugins", "dispatch-pure"), root); err != nil {
		t.Fatal(err)
	}
	return root
}

func pureSession(t *testing.T, root, workspace string) plugins.DispatchSessionIntent {
	t.Helper()
	p, err := plugins.Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	host, err := p.DispatcherManifest("task")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(`{"request":"pure"}`))
	return plugins.DispatchSessionIntent{Intent: plugins.DispatchIntent{Scope: plugins.DispatchScope{Version: 1, RequestID: "pure", RequestDigest: hex.EncodeToString(sum[:]), Skill: "task", Workspace: workspace, OriginalRoot: root, OriginalDigest: p.Digest(), HostDigest: host.Digest()}, DerivedRoot: root, DerivedDigest: p.Digest(), Inputs: map[string]any{"prompt": "PRIVATE_ASSIGNMENT_CANARY", "input": map[string]any{"sequence": json.Number("9007199254740993")}}}, CorrelationKey: "leaf", Purpose: "validation", ResultWorkflow: "workflows/main.yml", ResultJob: "explain", ResultStep: "session"}
}

func requirePureTestIdentity(t *testing.T) {
	t.Helper()
	if buildinfo.Dirty != "false" || len(buildinfo.Commit) != 40 || len(buildinfo.SourceFingerprint) != 64 {
		t.Skip("requires recorded deterministic test binary metadata; no live-provider qualification")
	}
}

func TestDispatcherInstalledPureConsumerLeavesHaveNoControllerEffects(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"codex", "claude"} {
		for _, variant := range []string{"assess-validate.yml", "configure-explain.yml", "rejected", "pending"} {
			t.Run(target+"/"+variant, func(t *testing.T) {
				entry := variant
				if variant == "rejected" || variant == "pending" {
					entry = "configure-explain.yml"
				}
				root := installedPurePackage(t, target, entry, variant)
				workspace := sessionWorkspace(t)
				// Command/provider/login/container sentinels and a local gateway
				// would record any unintended call. No live service is configured.
				tools := t.TempDir()
				marker := filepath.Join(tools, "called")
				for _, name := range []string{"probe", "node", "codex", "claude", "gh", "docker", "curl"} {
					if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\necho called >> '"+marker+"'\nexit 91\n"), 0700); err != nil {
						t.Fatal(err)
					}
				}
				var network atomic.Int32
				gateway := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { network.Add(1) }))
				defer gateway.Close()
				config := string(mustReadDispatcherFile(t, filepath.Join(workspace, "agents.yml")))
				config = strings.Replace(config, "    model:", "    command: "+filepath.Join(tools, "probe")+"\n    model:", 1)
				config = strings.Replace(config, "mode: native,", "mode: gateway, endpoint: '"+gateway.URL+"',", 1)
				if err := os.WriteFile(filepath.Join(workspace, "agents.yml"), []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"json.py", "pathlib.py", "sitecustomize.py", "engine_bootstrap.py"} {
					if err := os.WriteFile(filepath.Join(workspace, name), []byte("raise RuntimeError('hostile target import')\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PYTHONPATH", workspace)
				t.Setenv("PYTHONHOME", workspace)
				t.Setenv("PATH", tools)
				t.Setenv("DISPATCH_FIXTURE_TOKEN", "PURE_SECRET_VALUE_CANARY")
				// A portable mode guard supplements the separate enforced mount
				// fixture. It is not presented as a read-only mount under root.
				if err := os.Chmod(root, 0555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(root, 0755) })
				before, err := plugins.Capture(root)
				if err != nil {
					t.Fatal(err)
				}
				ensures := 0
				ops := DispatcherSessionOperations(filepath.Join(workspace, ".agent-workflow"), workspace, func(context.Context) error { ensures++; return errors.New("controller must remain cold") })
				request, _ := json.Marshal(map[string]any{"inputs": map[string]any{"prompt": "PRIVATE_ASSIGNMENT_CANARY", "input": map[string]any{"sequence": json.Number("9007199254740993")}}})
				raw, err := plugins.Dispatch(t.Context(), python, root, workspace, "pure", "task", request, os.Stderr, ops)
				if err != nil {
					t.Fatal(err)
				}
				var p plugins.DispatchPurePlanEvidence
				if json.Unmarshal(raw, &p) != nil || p.Version != 1 || p.Kind != "dispatcher-plan-pure-v1" || p.SelectionBinding != "captured-config-only" || p.ExecutionAuthority != "none" || p.LocalRuntime != "not_checked" || p.LiveConformance != "not_checked" || p.SelectedRole != "native" || p.SelectedRuntime != "claude-sdk@"+clirunner.ClaudeSDKVersion || p.ConfigSHA256 == "" || p.SourcesDigest == "" || p.HostDigest == "" || len(p.Occurrences) != 1 {
					t.Fatal("pure scoped evidence missing", string(raw))
				}
				o := p.Occurrences[0]
				switch variant {
				case "rejected":
					if p.Bound || p.Admitted || p.Identity != "" || o.Status != "unadmitted" || o.Reason != "unsupported_catalog_member_controls" || o.EffectiveControls != nil {
						t.Fatal("rejected controls gained authority", string(raw))
					}
				case "pending":
					if !p.Bound || !p.Pending || p.Admitted || p.Identity == "" || o.Status != "pending" || o.EffectiveControls != nil {
						t.Fatal("pending controls gained blanket authority", string(raw))
					}
				default:
					definition := "validator/configuration-validator.yaml"
					if entry == "configure-explain.yml" {
						definition = "agents/configuration.yaml"
					}
					sum := sha256.Sum256(mustReadDispatcherFile(t, filepath.Join(root, "workflows", definition)))
					if !p.Bound || !p.Admitted || p.Pending || p.Identity == "" || o.EffectiveControls == nil || o.EffectiveControls.Model != "configured-model" || o.DefinitionSHA256 != hex.EncodeToString(sum[:]) || o.DefinitionDigest == "" || o.ControlsDigest == "" || o.OutputDigest == "" || o.RuntimePolicy == nil || o.RuntimePolicy.Mode != "read-only" {
						t.Fatal("supported controls not independently bound", string(raw))
					}
				}
				for _, secret := range []string{"PURE_SECRET_VALUE_CANARY", "DISPATCH_FIXTURE_TOKEN", "PRIVATE_ASSIGNMENT_CANARY", "9007199254740993", "bridge.mjs", gateway.URL, workspace, root} {
					if strings.Contains(string(raw), secret) {
						t.Fatal("private configuration escaped pure evidence", secret, string(raw))
					}
				}
				after, err := plugins.Capture(root)
				if err != nil || before.Digest() != after.Digest() || !reflect.DeepEqual(before.Manifest(), after.Manifest()) || ensures != 0 || network.Load() != 0 {
					t.Fatal("pure inspection changed package or invoked controller/network", err, ensures, network.Load())
				}
				for _, name := range []string{marker, filepath.Join(workspace, ".agent-workflow"), filepath.Join(workspace, "provider-effects")} {
					if _, err := os.Lstat(name); !os.IsNotExist(err) {
						t.Fatal("pure inspection created state or process effect", name, err)
					}
				}
			})
		}
	}
}

func TestDispatcherPureInspectionLeavesRetainedQueueCold(t *testing.T) {
	requirePureTestIdentity(t)
	root := installedPurePackage(t, "codex", "configure-explain.yml", "")
	workspace := sessionWorkspace(t)
	if err := os.MkdirAll(filepath.Join(workspace, "workflows"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "workflows/queued.yml"), []byte("jobs: {work: {steps: [{argv: [sh, -c, 'echo resumed > queue-resumed']}]}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(workspace, ".agent-workflow")
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
	if err != nil {
		t.Fatal(err)
	}
	roles, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := &workflows.Executor{Store: store, WorkspaceDir: workspace, Roles: roles}
	run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: "workflows/queued.yml"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// Hash every retained file with the store closed. Inspection may not open
	// it or create SQLite journals, locks, sockets or admission records.
	state := func() map[string][32]byte {
		files := map[string][32]byte{}
		err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				files[name] = sha256.Sum256(mustReadDispatcherFile(t, name))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := state()
	i := pureSession(t, root, workspace)
	ensures := 0
	var client *Client
	ops := DispatcherSessionOperations(dir, workspace, func(context.Context) error {
		ensures++
		_, client, _ = startSessionController(t, workspace)
		return nil
	})
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	request, _ := json.Marshal(map[string]any{"inputs": i.Intent.Inputs})
	raw, err := plugins.Dispatch(t.Context(), python, root, workspace, "pure", "task", request, os.Stderr, ops)
	var p plugins.DispatchPurePlanEvidence
	if err != nil || json.Unmarshal(raw, &p) != nil || !p.Bound || ensures != 0 {
		t.Fatal("installed pure inspection started retained controller", string(raw), err, ensures)
	}
	if !reflect.DeepEqual(before, state()) {
		t.Fatal("pure inspection changed retained controller files")
	}
	if _, err := os.Stat(filepath.Join(workspace, "queue-resumed")); !os.IsNotExist(err) {
		t.Fatal("pure inspection resumed queued work", err)
	}
	// Existing inspect_plan still ensures the configured controller and thus
	// resumes already-admitted work. Only the new operation stays cold.
	if _, err := ops.InspectPlan(t.Context(), i); err != nil || ensures != 1 {
		t.Fatal("legacy inspection lifecycle changed", err, ensures)
	}
	awaitDispatcherSessionStatus(t, client, run.ID, workflows.RunStatusSucceeded)
	if _, err := os.Stat(filepath.Join(workspace, "queue-resumed")); err != nil {
		t.Fatal("legacy inspection did not retain queued recovery behavior", err)
	}
}

func TestDispatcherPureBindingRejectsDriftAtBothAdmissionStages(t *testing.T) {
	requirePureTestIdentity(t)
	for _, stage := range []string{"pure-to-configured", "configured-to-start"} {
		for _, change := range []string{"input", "config", "definition", "workflow", "package", "runtime", "grants", "actual-controller"} {
			t.Run(stage+"/"+change, func(t *testing.T) {
				root := installedPurePackage(t, "claude", "configure-explain.yml", "")
				workspace := sessionWorkspace(t)
				i := pureSession(t, root, workspace)
				p, err := plugins.InspectDispatchPlanPure(t.Context(), i)
				if err != nil || !p.Bound {
					t.Fatal(p, err)
				}
				i.ExpectedPureIdentity = p.Identity
				cfg, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
				if err != nil {
					t.Fatal(err)
				}
				runner := &clirunner.Runner{Config: cfg, Workspace: workspace}
				server := &Server{Executor: &workflows.Executor{WorkspaceDir: workspace, Agents: runner}}
				if stage == "configured-to-start" {
					configured, err := server.InspectDispatcherPlan(t.Context(), i)
					if err != nil || !configured.Bound || configured.SelectionBinding != "actual-configured-runner" {
						t.Fatal(configured, err)
					}
					i.ExpectedIdentity = configured.Identity
				}
				configPath := filepath.Join(workspace, "agents.yml")
				config := string(mustReadDispatcherFile(t, configPath))
				switch change {
				case "input":
					i.Intent.Inputs["prompt"] = "changed input"
				case "config":
					config = strings.Replace(config, "configured-model", "changed-model", 1)
				case "runtime":
					config = strings.Replace(config, "agent-runtime: native", "agent-runtime: other", 1) + "  other:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: other-model\n    tools: [Read]\n    authentication: {mode: native, credential-env: DISPATCH_FIXTURE_TOKEN}\n"
				case "grants":
					config = strings.Replace(config, "tools: [Read, Bash]", "tools: [Read]\n    mcp-grants: [{server: engine, tool: worker_status}]", 1)
				case "definition":
					name := filepath.Join(root, "workflows/agents/configuration.yaml")
					if err := os.WriteFile(name, append(mustReadDispatcherFile(t, name), []byte("model: changed-definition\n")...), 0644); err != nil {
						t.Fatal(err)
					}
				case "package":
					if err := os.WriteFile(filepath.Join(root, "resources/value"), []byte("changed package"), 0644); err != nil {
						t.Fatal(err)
					}
				case "workflow":
					name := filepath.Join(root, "workflows/main.yml")
					if err := os.WriteFile(name, append(mustReadDispatcherFile(t, name), []byte("\n# changed captured workflow\n")...), 0644); err != nil {
						t.Fatal(err)
					}
				case "actual-controller":
					role := runner.Config.Agents["native"]
					role.Tools = []string{"Write"}
					runner.Config.Agents["native"] = role
				}
				if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
				// A changed package with freshly declared digests must still fail
				// the old binding; stale package digests also fail capture itself.
				if change == "definition" || change == "workflow" || change == "package" {
					fresh := pureSession(t, root, workspace)
					i.Intent.Scope.OriginalDigest = fresh.Intent.Scope.OriginalDigest
					i.Intent.DerivedDigest = fresh.Intent.DerivedDigest
				}
				if change != "actual-controller" {
					ensures := 0
					ops := DispatcherSessionOperations(filepath.Join(workspace, ".agent-workflow"), workspace, func(context.Context) error { ensures++; return errors.New("must reject before ensure") })
					var err error
					if stage == "pure-to-configured" {
						_, err = ops.InspectPlan(t.Context(), i)
					} else {
						_, err = ops.StartSession(t.Context(), i)
					}
					if err == nil || !strings.Contains(err.Error(), "pure plan identity differs") || ensures != 0 {
						t.Fatal("structural drift reached controller startup", err, ensures)
					}
				}
				if stage == "pure-to-configured" {
					_, err = server.InspectDispatcherPlan(t.Context(), i)
				} else {
					_, err = server.StartDispatcherSession(t.Context(), i)
				}
				if err == nil || change == "actual-controller" && !strings.Contains(err.Error(), "configured dispatcher runtime selection differs") {
					t.Fatal("independent controller capture accepted drift", err)
				}
				if _, err := os.Stat(filepath.Join(workspace, ".agent-workflow")); !os.IsNotExist(err) {
					t.Fatal("rejected current request created state", err)
				}
			})
		}
	}
}

func TestDispatcherPureSameProviderRolesBindIndependentControlsAndGrants(t *testing.T) {
	requirePureTestIdentity(t)
	root := installedPurePackage(t, "claude", "configure-explain.yml", "")
	name := filepath.Join(root, "workflows/agents/configuration.yaml")
	if err := os.WriteFile(name, []byte(strings.Replace(string(mustReadDispatcherFile(t, name)), "tool-policy: \"read-only\"\n", "", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	workspace := sessionWorkspace(t)
	config := "agent-runtime: reader\nagents:\n  reader:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: reader-model\n    tools: [Read]\n    mcp-grants: [{server: engine, tool: worker_status}]\n    authentication: {mode: native, credential-env: DISPATCH_FIXTURE_TOKEN}\n  writer:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: writer-model\n    tools: [Read, Write]\n    mcp-grants: [{server: engine, tool: worker_send}]\n    authentication: {mode: native, credential-env: DISPATCH_FIXTURE_TOKEN}\n"
	configPath := filepath.Join(workspace, "agents.yml")
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	i := pureSession(t, root, workspace)
	reader, err := plugins.InspectDispatchPlanPure(t.Context(), i)
	if err != nil || !reader.Bound || !reader.Admitted || len(reader.Occurrences) != 1 || reader.Occurrences[0].EffectiveControls == nil {
		t.Fatal(reader, err)
	}
	config = strings.Replace(config, "agent-runtime: reader", "agent-runtime: writer", 1)
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	writer, err := plugins.InspectDispatchPlanPure(t.Context(), i)
	if err != nil || !writer.Bound || !writer.Admitted || len(writer.Occurrences) != 1 || writer.Occurrences[0].EffectiveControls == nil {
		t.Fatal(writer, err)
	}
	r, w := reader.Occurrences[0], writer.Occurrences[0]
	if reader.SelectedRuntime != writer.SelectedRuntime || reader.SelectedRole != "reader" || writer.SelectedRole != "writer" || reader.Identity == writer.Identity || r.RoleIdentity == w.RoleIdentity || !reflect.DeepEqual(r.EffectiveControls.NativeTools, []string{"Read"}) || !reflect.DeepEqual(w.EffectiveControls.NativeTools, []string{"Read", "Write"}) || len(r.EffectiveControls.BrokerGrants) != 1 || len(w.EffectiveControls.BrokerGrants) != 1 || r.EffectiveControls.BrokerGrants[0].Tool != "worker_status" || w.EffectiveControls.BrokerGrants[0].Tool != "worker_send" {
		t.Fatal("same-provider roles collapsed", reader, writer)
	}
}
