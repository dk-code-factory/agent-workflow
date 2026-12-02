package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
)

func TestDispatcherCLIReuseOperationsStayCold(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	source, workspace := t.TempDir(), t.TempDir()
	write := func(root, name, contents string) {
		t.Helper()
		target := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(source, "plugin.yaml", fmt.Sprintf("schema-version: 1\nname: reuse-cli\nversion: 1.0.0\nengine-version: %s\nhosts: [codex, claude]\nskills: [{name: task, path: skills/task/SKILL.md, workflow: workflows/main.yml, host-dispatcher: {protocol-version: 1, entrypoint: host/main.py}}]\n", buildinfo.Version))
	write(source, "skills/task/SKILL.md", "---\nname: task\ndescription: Inspect reuse fixture\n---\nUse the workflow.\n")
	write(source, "workflows/main.yml", "jobs: {work: {steps: [{id: result, uses: agent/run, with: {agent: reviewer.yaml, prompt: Private task}}]}}\n")
	write(source, "workflows/reviewer.yaml", "name: reviewer\ndescription: Review\ninstructions: Private instructions\n")
	write(source, "host/main.py", `def dispatch(context,engine):
    scope=context['scope']
    identity=engine.package_identity(root=scope['original_root'])
    intent={'scope':scope,'derived_root':scope['original_root'],'derived_digest':identity['digest'],'inputs':{}}
    if context['request']['enclosing']:
        return engine.inspect_workflow_reuse_v1(workflow={'intent':intent})
    return engine.inspect_plan_reuse_v1(session={'intent':intent,'correlation_key':'cli-leaf','purpose':'validation','result_workflow':'workflows/main.yml','result_job':'work','result_step':'result'})
`)
	output := filepath.Join(t.TempDir(), "built")
	if _, err := plugins.Build(source, output, []string{"codex"}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(output, "reuse-cli/plugins/reuse-cli")
	write(workspace, "agents.yml", "agent-runtime: native\nagents:\n  native:\n    provider: claude-sdk\n    bridge: bridge.mjs\n    model: fixture-model\n    tools: [Read]\n    authentication: {mode: native, credential-env: PRIVATE_TOKEN_REFERENCE}\n")
	write(workspace, "node_modules/@anthropic-ai/claude-agent-sdk/package.json", `{ "version": "0.3.332" }`)
	write(workspace, "bridge.mjs", "throw new Error('provider must never start');\n")
	requestFile := filepath.Join(t.TempDir(), "request.json")
	t.Setenv("AGENT_WORKFLOW_DISPATCH_PYTHON", python)
	t.Setenv("PATH", "")
	for _, enclosing := range []bool{false, true} {
		raw, _ := json.Marshal(map[string]any{"enclosing": enclosing})
		write(filepath.Dir(requestFile), filepath.Base(requestFile), string(raw))
		var out, diagnostic bytes.Buffer
		if err := command(t.Context(), []string{"plugin", "dispatch", "--plugin-root", root, "--workspace", workspace, "--request-id", "cli-reuse", "--request-file", requestFile, "task"}, &out, &diagnostic); err != nil {
			t.Fatal(err, diagnostic.String())
		}
		var p plugins.DispatchReusePlanEvidence
		if err := json.Unmarshal(out.Bytes(), &p); err != nil || p.Version != 1 || p.Kind != "dispatcher-plan-reuse-v1" || p.Provenance == nil || p.Provenance.ExecutionAuthority != "none" || len(p.Occurrences) != 1 {
			t.Fatal("missing CLI scoped projection", out.String(), err)
		}
		if buildinfo.Dirty != "false" && (p.Occurrences[0].Status != "unverified" || p.Occurrences[0].Identity != "") {
			t.Fatal("ordinary unverified test binary gained scoped identity", out.String())
		}
		for _, value := range []string{workspace, root, "PRIVATE_TOKEN_REFERENCE", "Private task", "Private instructions", "bridge.mjs"} {
			if strings.Contains(out.String(), value) {
				t.Fatal("CLI exposed private data", value)
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(workspace, ".agent-workflow")); !os.IsNotExist(err) {
		t.Fatal("cold CLI projection started controller or created state", err)
	}
}
