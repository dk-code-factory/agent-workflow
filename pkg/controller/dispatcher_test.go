package controller

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

func dispatcherControllerPackage(t *testing.T, value, engine string) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	writePackage(t, root, "dispatch-fixture", value, "on: {workflow_call: {inputs: {payload: {type: string}}}}\njobs: {task: {steps: [{argv: [sh, -c, 'echo effect > must-not-execute']}]}}\n")
	d, err := plugins.ReadDescriptor(root)
	if err != nil {
		t.Fatal(err)
	}
	d.EngineVersion = engine
	d.Skills[0].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
	d.Resources = append(d.Resources, "dispatchers")
	for _, name := range []string{"host", "dispatchers"} {
		if err = os.Mkdir(filepath.Join(root, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	encoded, _ := yaml.Marshal(d)
	for name, data := range map[string][]byte{"plugin.yaml": encoded, "host/main.py": []byte("raise RuntimeError('host must not execute during capture')\n"), plugins.DispatcherRecordPath("task"): []byte(`{}`)} {
		if err = os.WriteFile(filepath.Join(root, name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	p, err := plugins.Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := p.DispatcherManifest("task")
	encoded, _ = json.Marshal(m)
	if err = os.WriteFile(filepath.Join(root, plugins.DispatcherRecordPath("task")), encoded, 0644); err != nil {
		t.Fatal(err)
	}
	p, err = plugins.Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, p.Digest(), m.Digest()
}

func TestDispatcherControllerPreparationAndRetainedProjection(t *testing.T) {
	workspace := t.TempDir()
	original, sourceDigest, hostDigest := dispatcherControllerPackage(t, "original", buildinfo.Version)
	derived, derivedDigest, _ := dispatcherControllerPackage(t, "specialized", buildinfo.Version)
	intent := plugins.DispatchIntent{Scope: plugins.DispatchScope{Version: 1, RequestID: "original-intent", RequestDigest: strings.Repeat("a", 64), Skill: "task", Workspace: workspace, OriginalRoot: original, OriginalDigest: sourceDigest, HostDigest: hostDigest}, DerivedRoot: derived, DerivedDigest: derivedDigest}
	store, err := workflows.OpenSQLite(filepath.Join(workspace, ".agent-workflow"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		store.Close()
		_ = filepath.WalkDir(filepath.Join(workspace, ".agent-workflow/assets"), func(name string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(name, 0700)
			}
			return err
		})
	})
	s := &Server{Store: store, Executor: &workflows.Executor{WorkspaceDir: workspace, Store: store, MaxParallel: 1}}
	source, err := s.prepareDispatcher(intent)
	if err != nil || source.Binding.Digest != derivedDigest || *source.Binding.Dispatch != intent.Scope.Provenance() {
		t.Fatal("controller did not capture exact derived admission", source, err)
	}
	ordinary, _ := plugins.Capture(original)
	if _, err = ordinary.Admission("task"); err == nil {
		t.Fatal("normal Admission bypassed dispatcher")
	}
	foreign := intent
	foreign.Scope.Workspace = t.TempDir()
	if _, err = s.prepareDispatcher(foreign); err == nil {
		t.Fatal("foreign controller workspace accepted")
	}
	wrongEngine := intent
	wrongEngine.Scope.OriginalRoot, wrongEngine.Scope.OriginalDigest, wrongEngine.Scope.HostDigest = dispatcherControllerPackage(t, "original", "0.0.1")
	wrongEngine.DerivedRoot, wrongEngine.DerivedDigest, _ = dispatcherControllerPackage(t, "specialized", "0.0.1")
	if _, err = s.prepareDispatcher(wrongEngine); err == nil {
		t.Fatal("different exact engine accepted")
	}
	// A successful client-side capture cannot attest later controller bytes.
	if _, err = plugins.CaptureDispatchAdmission(intent); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(derived, "resources/value"), []byte("changed after client capture"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = s.prepareDispatcher(intent); err == nil {
		t.Fatal("controller trusted client-side capture")
	}
	if err = os.WriteFile(filepath.Join(derived, "resources/value"), []byte("specialized"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Executor.Prepare(t.Context(), workflows.RunRequest{Package: source, Ref: source.Binding.Workflow, RequestID: "replacement"}); err == nil {
		t.Fatal("dispatcher provenance accepted a replacement admission ID")
	}
	run, err := s.Executor.Prepare(t.Context(), workflows.RunRequest{Package: source, Ref: source.Binding.Workflow, RequestID: intent.Scope.RequestID, Inputs: map[string]any{"payload": "private-input"}, SecretRefs: map[string]string{"TOKEN": "PRIVATE_ENV"}, Metadata: map[string]any{"allowance": 7, "private": "private-metadata"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(workspace, "must-not-execute")); !os.IsNotExist(err) {
		t.Fatal("preparation dispatched target effect", err)
	}
	run.Outputs = map[string]any{"private": "private-output"}
	if err = store.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	_, before, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	clone := *source.Binding.Dispatch
	copyBinding := source.Binding
	copyBinding.Dispatch = &clone
	if !workflows.SamePackage(&source.Binding, &copyBinding) {
		t.Fatal("equal copied provenance differs")
	}
	clone.RequestDigest = strings.Repeat("f", 64)
	if workflows.SamePackage(&source.Binding, &copyBinding) {
		t.Fatal("changed provenance deduplicates")
	}
	source.Binding.Dispatch.RequestDigest = clone.RequestDigest
	for _, root := range []string{original, derived} {
		if err = os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := workflows.OpenSQLite(store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	if _, err = store.DispatchRequest(t.Context(), "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("missing request did not remain missing", err)
	}
	retained, err := store.DispatchRequest(t.Context(), intent.Scope.RequestID)
	if err != nil || retained.RunID != run.ID || retained.Package.Digest != derivedDigest || retained.Provenance != intent.Scope.Provenance() {
		t.Fatal("retained projection changed original identity", retained, err)
	}
	inspected, err := store.DispatchRun(t.Context(), run.ID)
	if err != nil || !reflect.DeepEqual(retained, inspected) {
		t.Fatal("retained inspection differs", inspected, err)
	}
	raw, _ := json.Marshal(retained)
	for _, forbidden := range []string{"private-input", "private-metadata", "private-output", "PRIVATE_ENV", "assets", "inputs", "secret_refs", "roles", "allowance", original, derived} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("projection exposes unsafe snapshot data", forbidden)
		}
	}
	_, after, err := store.Load(t.Context(), run.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("lookup changed retained allowance or snapshot", err)
	}
	runs, err := store.List(t.Context())
	if err != nil || len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatal("lookup created replacement work", runs, err)
	}
}
