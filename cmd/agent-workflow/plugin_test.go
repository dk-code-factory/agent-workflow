package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDispatcherCLIReadOnlyMissingStateAndBoundedRequest(t *testing.T) {
	workspace := t.TempDir()
	var out, diagnostic bytes.Buffer
	if err := command(t.Context(), []string{"status", "--workspace", workspace, "--request-id", "missing", "--dispatch-provenance"}, &out, &diagnostic); err == nil || out.Len() != 0 {
		t.Fatal("missing read-only lookup exposed data", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".agent-workflow")); !os.IsNotExist(err) {
		t.Fatal("lookup created state", err)
	}
	request := filepath.Join(t.TempDir(), "request.json")
	for _, raw := range []string{strings.Repeat("x", (1<<20)+1), "{} {}"} {
		if err := os.WriteFile(request, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := command(t.Context(), []string{"plugin", "dispatch", "--plugin-root", workspace, "--workspace", workspace, "--request-id", "original", "--request-file", request, "task"}, &out, &diagnostic); err == nil {
			t.Fatal("invalid request crossed dispatch boundary")
		}
	}
	id := strings.Repeat("a", 32)
	legacy := filepath.Join(workspace, ".agent-workflow/runs", id+".json")
	if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte(`{"outputs":{"private":"legacy-secret"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := command(t.Context(), []string{"status", "--workspace", workspace, "--dispatch-provenance", id}, &out, &diagnostic); err == nil || out.Len() != 0 {
		t.Fatal("typed status fell back to legacy payload", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(workspace, ".agent-workflow/state.db")); !os.IsNotExist(err) {
		t.Fatal("inspection created/migrated database", err)
	}
}

func TestPluginDispatcherOffline(t *testing.T) {
	t.Setenv("PATH", "")
	var out, errout bytes.Buffer
	if err := command(t.Context(), []string{"plugin", "--help"}, &out, &errout); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"plugin", "unknown"}, {"plugin", "init"}, {"plugin", "init", "name", "--workflow", "x"}, {"plugin", "add-skill", "name"}} {
		if err := command(t.Context(), args, &out, &errout); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestPluginCLIInitAndImport(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", "")
	var out, errout bytes.Buffer
	if err := command(t.Context(), []string{"plugin", "init", "demo"}, &out, &errout); err != nil {
		t.Fatal(err)
	}
	if err := command(t.Context(), []string{"plugin", "add-skill", "--plugin", "demo", "--workflow", "demo/workflows/main.yml", "second"}, &out, &errout); err != nil {
		t.Fatal(err)
	}
	if err := command(t.Context(), []string{"plugin", "init", "--workflow", "demo/workflows/main.yml", "third"}, &out, &errout); err != nil {
		t.Fatal(err)
	}
}
