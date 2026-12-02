package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestRetainedControllerConfigLegacyAndIntegrityErrors(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-workflow")
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := strings.Repeat("a", 32)
	want := clirunner.Config{}
	want.Controller.MaxQueued = 17
	roles, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Admit(t.Context(), &workflows.Run{Version: 1, ID: id, OriginID: id, Status: workflows.RunStatusInterrupted}, workflows.Snapshot{Version: 1, Roles: roles, Metadata: map[string]any{"origin_run_id": id}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "agents.yml")
	for _, config := range []string{"missing", "invalid: [", "controller: {max-queued: 19}"} {
		if config != "missing" {
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := retainedControllerConfig(t.Context(), dir, root, path, id)
		if err != nil || got.Controller.MaxQueued != 17 {
			t.Fatalf("legacy settings changed for %s: %+v %v", config, got, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE runs SET snapshot=? WHERE id=?", `{"version":1,"native_plan":{}}`, id); err != nil {
		t.Fatal(err)
	}
	_, err = retainedControllerConfig(t.Context(), dir, root, path, id)
	if err == nil || err.Error() != "invalid_retained_native_plan" {
		t.Fatalf("integrity failure replaced by config discovery: %v", err)
	}
}
