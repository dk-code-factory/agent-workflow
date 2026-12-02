package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
)

const installedReuseDispatcher = `def dispatch(context,engine):
    data,scope=context['request'],context['scope']
    identity=engine.package_identity(root=scope['original_root'])
    intent={'scope':dict(scope),'derived_root':scope['original_root'],'derived_digest':identity['digest'],'inputs':data['inputs']}
    if data.get('foreign'):intent['scope']['request_id']='foreign-request'
    if data.get('enclosing'):
        workflow={'intent':intent}
        if data.get('expected_pure_identity'):workflow['expected_pure_identity']=data['expected_pure_identity']
        if data.get('legacy'):return engine.inspect_workflow_pure_v1(workflow=workflow)
        return engine.inspect_workflow_reuse_v1(workflow=workflow)
    session={'intent':intent,'correlation_key':'reuse-leaf','purpose':'validation','result_workflow':'workflows/main.yml','result_job':'explain','result_step':'session'}
    if data.get('expected_pure_identity'):session['expected_pure_identity']=data['expected_pure_identity']
    if data.get('legacy'):return engine.inspect_plan_pure_v1(session=session)
    return engine.inspect_plan_reuse_v1(session=session)
`

// The mandatory dispatcher-installed gate injects test-only build metadata and
// rejects every skip. No release/provider qualification follows from this test.
func TestDispatcherInstalledScopedReuseEvidence(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"codex", "claude"} {
		for _, enclosing := range []bool{false, true} {
			name := target + "/subsidiary"
			if enclosing {
				name = target + "/enclosing"
			}
			t.Run(name, func(t *testing.T) {
				root := installedPurePackage(t, target, "configure-explain.yml", "reuse")
				workspace := sessionWorkspace(t)
				configPath := filepath.Join(workspace, "agents.yml")
				config := string(mustReadDispatcherFile(t, configPath))
				config = strings.Replace(config, "    model:", "    instructions: [role.md]\n    model:", 1)
				config += "  sibling:\n    provider: codex-app-server\n    model: unrelated-model\n    authentication: {mode: native, credential-file: credential-reference-only}\n"
				write := func(name, text string) {
					t.Helper()
					if err := os.WriteFile(name, []byte(text), 0600); err != nil {
						t.Fatal(err)
					}
				}
				write(configPath, config)
				write(filepath.Join(workspace, "role.md"), "SCOPED_PRIVATE_INSTRUCTIONS")
				marker := filepath.Join(t.TempDir(), "provider-called")
				sentinel := filepath.Join(t.TempDir(), "probe")
				write(sentinel, "#!/bin/sh\necho called >> '"+marker+"'\nexit 91\n")
				if err := os.Chmod(sentinel, 0700); err != nil {
					t.Fatal(err)
				}
				config = strings.Replace(config, "    model:", "    command: '"+sentinel+"'\n    model:", 1)
				write(configPath, config)
				ensures := 0
				ops := DispatcherSessionOperations(filepath.Join(workspace, ".agent-workflow"), workspace, func(context.Context) error { ensures++; return errors.New("reuse must stay cold") })
				call := func(id string, extra map[string]any) (json.RawMessage, error) {
					t.Helper()
					data := map[string]any{"enclosing": enclosing, "inputs": map[string]any{"prompt": "SCOPED_PRIVATE_PROMPT", "input": map[string]any{"unused": "request-original"}}}
					for k, v := range extra {
						data[k] = v
					}
					request, _ := json.Marshal(data)
					return plugins.Dispatch(t.Context(), python, root, workspace, id, "task", request, os.Stderr, ops)
				}
				inspect := func(id string, extra map[string]any) plugins.DispatchReusePlanEvidence {
					t.Helper()
					raw, err := call(id, extra)
					if err != nil {
						t.Fatal(err)
					}
					var p plugins.DispatchReusePlanEvidence
					if err := json.Unmarshal(raw, &p); err != nil || p.Version != 1 || p.Kind != "dispatcher-plan-reuse-v1" || p.Provenance == nil || !p.Provenance.Admitted || len(p.Occurrences) != 1 || p.Occurrences[0].Status != "admitted" || len(p.Occurrences[0].Identity) != 64 {
						t.Fatal("missing public scoped reuse evidence", string(raw), err)
					}
					for _, value := range []string{workspace, root, sentinel, "DISPATCH_FIXTURE_TOKEN", "credential-reference-only", "SCOPED_PRIVATE_INSTRUCTIONS", "SCOPED_PRIVATE_PROMPT"} {
						if strings.Contains(string(raw), value) {
							t.Fatal("private data escaped scoped projection", value)
						}
					}
					return p
				}
				before, err := plugins.Capture(root)
				if err != nil {
					t.Fatal(err)
				}
				baseline := inspect("original", nil)
				pendingRoot := installedPurePackage(t, target, "configure-explain.yml", "reuse-pending")
				admittedRoot := root
				root = pendingRoot
				pendingRaw, pendingErr := call("pending", nil)
				root = admittedRoot
				var pending plugins.DispatchReusePlanEvidence
				if pendingErr != nil || json.Unmarshal(pendingRaw, &pending) != nil || pending.Provenance == nil || !pending.Provenance.Pending || len(pending.Occurrences) != 1 || pending.Occurrences[0].Status != "pending" || pending.Occurrences[0].Identity != "" || pending.Occurrences[0].RuntimeIdentity != "" {
					t.Fatal("pending installed occurrence gained reuse evidence", string(pendingRaw), pendingErr)
				}
				legacyRaw, err := call("original", map[string]any{"legacy": true})
				if err != nil {
					t.Fatal(err)
				}
				var legacy plugins.DispatchPurePlanEvidence
				if json.Unmarshal(legacyRaw, &legacy) != nil {
					t.Fatal(string(legacyRaw))
				}
				// The host's legacy flag changes request provenance, while preserving
				// the existing pure operation's independent wire contract.
				if legacy.Identity == "" || legacy.ExecutionAuthority != "none" {
					t.Fatal("legacy pure contract changed")
				}
				write(configPath, strings.Replace(config, "unrelated-model", "unrelated-model-changed", 1))
				sibling := inspect("another-enclosing-request", map[string]any{"inputs": map[string]any{"prompt": "SCOPED_PRIVATE_PROMPT", "input": map[string]any{"unused": "changed-unrelated-task-input"}}})
				if sibling.Occurrences[0].Identity != baseline.Occurrences[0].Identity || sibling.Provenance.Identity == baseline.Provenance.Identity || sibling.Provenance.ConfigSHA256 == baseline.Provenance.ConfigSHA256 || sibling.Provenance.RequestDigest == baseline.Provenance.RequestDigest {
					t.Fatal("scoped/global identity separation lost", baseline, sibling)
				}
				write(filepath.Join(workspace, "role.md"), "SCOPED_PRIVATE_INSTRUCTIONS changed")
				relevant := inspect("relevant", nil)
				if relevant.Occurrences[0].Identity == baseline.Occurrences[0].Identity {
					t.Fatal("resolved instructions did not invalidate public evidence")
				}
				if _, err := call("foreign", map[string]any{"foreign": true}); err == nil {
					t.Fatal("foreign scope gained scoped reuse evidence")
				}
				if _, err := call("drift", map[string]any{"expected_pure_identity": baseline.Provenance.Identity}); err == nil {
					t.Fatal("scoped equality replaced exact pure binding")
				}
				after, err := plugins.Capture(root)
				if err != nil || ensures != 0 || !reflect.DeepEqual(before.Manifest(), after.Manifest()) {
					t.Fatal("reuse inspection mutated package or touched controller", err, ensures)
				}
				for _, name := range []string{marker, filepath.Join(workspace, ".agent-workflow"), filepath.Join(workspace, "provider-effects")} {
					if _, err := os.Lstat(name); !os.IsNotExist(err) {
						t.Fatal("reuse inspection caused effects", name, err)
					}
				}
			})
		}
	}
}
