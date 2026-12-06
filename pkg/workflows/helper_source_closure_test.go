package workflows

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

const helperSourceClosureQuery = `{"operation":"get_current_source_closure_v1"}`

// This boundary pins genuine owned helper files without starting a container.
// Its image/runtime metadata is explicitly deterministic fixture data.
type sourceClosureBoundary struct {
	*nativeDependencyBoundary
}

func (b *sourceClosureBoundary) CheckDefinitions(all map[string]*Workflow) error {
	for _, w := range all {
		for id, job := range w.Jobs {
			if job.Container != nil && job.Container.Implementation == nil {
				job.Container.Implementation = &ContainerImplementation{ContractVersion: 1, Selection: containerapi.Selection{Transport: "source-closure-fixture"}, Image: containerapi.Image{ID: "source-closure-fixture"}}
				w.Jobs[id] = job
			}
		}
	}
	return b.executor.pinHelperBundles(context.Background(), all)
}

func sourceClosureEndpoint(t *testing.T, nested ...bool) (*taskStateService, *SQLiteStore, *Run, context.Context, ActionContext, *NativePlanCapture) {
	t.Helper()
	source := `jobs:
  accept:
    container: {files: [helpers/]}
    steps:
      - id: accept
        argv: [python3, /actions/helpers/action.py]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
        input: {}
`
	var ac ActionContext
	e, store, engine, boundary, req := nativeDependencyFixture(t, source, func(_ context.Context, _ *taskStateService, original ActionContext) error {
		ac = original
		return nil
	})
	e.Boundary = &sourceClosureBoundary{boundary}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		if len(nested) == 1 && nested[0] {
			for i := range record.Sources {
				if record.Sources[i].Input.Path == "workflows/main.yml" {
					record.Sources[i].Input.Data = []byte("jobs: {call: {uses: workflows/helper.yml}}\n")
				}
			}
			record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/helper.yml", Mode: 0644, Data: []byte("on: {workflow_call: {}}\n" + source)}})
		}
		record.Sources = append(record.Sources,
			NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "originals", Mode: fs.ModeDir | 0750}},
			NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "originals/closure.json", Mode: 0640, Data: []byte(`{"original":true}`)}},
			NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "originals/empty", Mode: 0600, Data: []byte{}}},
			NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/helpers/executable", Mode: 0750, Data: []byte("fixed helper bytes\n")}})
	})
	entries, paths := []AssetInput{}, []string{}
	for _, source := range req.NativePlan.Capture.sources {
		entries, paths = append(entries, source.Input), append(paths, source.Input.Path)
	}
	manifest, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	req.Package.Entries, req.Package.Binding.Digest = entries, manifest.ID
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: req.Package.Binding, Paths: paths}
	})
	// The boundary pins source on the same original root as Run's private
	// executor copy; it never reads the mutable workspace or starts an image.
	req.runID = randomID()
	e.bundleOrigin, e.nativePlan = req.runID, req.NativePlan
	run, err := e.Run(t.Context(), req)
	if err != nil {
		t.Fatal("run", err)
	}
	if ac.AttemptID == "" || boundary.calls != 1 {
		t.Fatal("actual original helper did not execute through its journal", ac, boundary.calls)
	}
	// Reopen under a fresh owner while retaining the actual completed helper's
	// original physical action. This does not replay the completed helper.
	run.Status = RunStatusInterrupted
	if err = store.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	run, err = store.QueueResume(t.Context(), run.ID, "source-closure-recovery", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = RunStatusRunning
	if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx := fenceContext(t.Context(), run)
	service, err := e.newTaskStateService(ctx)
	if err != nil || service == nil {
		t.Fatal(service, err)
	}
	t.Cleanup(func() { _ = service.close() })
	return service, store, run, ctx, ac, req.NativePlan.Capture
}

func TestHelperSourceClosureAuthenticatesCompleteOriginalInventory(t *testing.T) {
	s, store, run, ctx, ac, capture := sourceClosureEndpoint(t)
	var before int
	_ = store.db.QueryRow("SELECT count(*) FROM events").Scan(&before)
	for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
		d, revoke, err := s.capability(ctx, phase, ac)
		if err != nil {
			t.Fatal(err)
		}
		code, raw := taskStateRPC(t, s, d.Token, helperSourceClosureQuery)
		var got HelperSourceClosureEvidence
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Kind != "helper-source-closure-v1" || got.ExecutionAuthority != "none" || got.CaptureIdentity != capture.Identity() || got.CurrentRun.RootRunID != run.ID || got.CurrentRun.Phase != phase || got.CurrentRun.RuntimeOwner.Generation <= got.CurrentRun.OriginalAction.Generation || got.HelperCapture.Workflow != got.CurrentRun.OriginalAction.Workflow || got.HelperCapture.Bundle.OriginID != run.ID {
			t.Fatalf("closure: %d %s", code, raw)
		}
		if !reflect.DeepEqual(got.SourceManifest, capture.SourceManifest()) || got.HelperCapture.Bundle.ID != actionHash(got.HelperCapture.Bundle.Files) {
			t.Fatal("original inventory identity differs", got)
		}
		bundlePath, err := store.HelperBundlePath(got.HelperCapture.Bundle)
		if err != nil {
			t.Fatal(err)
		}
		owned := map[string][]byte{}
		for i, alias := range got.HelperCapture.Aliases {
			file := got.HelperCapture.Bundle.Files[i]
			data, err := os.ReadFile(filepath.Join(bundlePath, alias.MountPath))
			if err != nil || alias.MountPath != file.Path || int64(len(data)) != file.Size || digestBytes(data) != file.SHA256 || file.Mode != 0444 && file.Mode != 0555 {
				t.Fatal("mounted alias differs", alias, file, err)
			}
			owned[alias.SourcePath] = data
		}
		for _, source := range got.Sources {
			if _, duplicate := owned[source.Path]; duplicate {
				t.Fatal("complement duplicated mounted source", source.Path)
			}
			owned[source.Path] = source.Data
		}
		for _, source := range capture.sources {
			if source.Input.Mode.IsDir() {
				continue
			}
			data, ok := owned[source.Input.Path]
			if !ok || string(data) != string(source.Input.Data) {
				t.Fatal("closure cannot reconstruct original source", source.Input.Path)
			}
		}
		if len(owned) != len(capture.files) || strings.Contains(string(raw), d.Token) || len(raw) > 1<<20 {
			t.Fatal("source response coverage/bounds differ")
		}
		revoke()
		if code, _ := taskStateRPC(t, s, d.Token, helperSourceClosureQuery); code != http.StatusUnauthorized {
			t.Fatal("revoked closure capability accepted", code)
		}
	}
	var after, groups int
	_ = store.db.QueryRow("SELECT count(*) FROM events").Scan(&after)
	_ = store.db.QueryRow("SELECT count(*) FROM task_groups").Scan(&groups)
	if before != after || groups != 0 {
		t.Fatal("source read changed durable authority", before, after, groups)
	}
}

func TestHelperSourceClosureRejectsSelectorsAndChangedAuthority(t *testing.T) {
	for _, injury := range []string{"selectors", "stale", "cancel", "finalizing", "admission", "helper-assets", "missing-action", "engine"} {
		t.Run(injury, func(t *testing.T) {
			s, store, run, ctx, ac, _ := sourceClosureEndpoint(t)
			actions := []ActionContext{ac}
			if injury == "missing-action" {
				actions = nil
			}
			d, revoke, err := s.capability(ctx, "bindings", actions...)
			if err != nil {
				t.Fatal(err)
			}
			defer revoke()
			if injury == "selectors" {
				for _, body := range []string{
					`{"operation":"get_current_source_closure_v1","path":"/etc/passwd"}`,
					`{"operation":"get_current_source_closure_v1","root":"foreign"}`,
					`{"operation":"get_current_source_closure_v1","offset":1}`,
					`{"operation":"get_current_source_closure_v1","operation":"get_current_source_closure_v1"}`,
					`{"Operation":"get_current_source_closure_v1"}`,
					helperSourceClosureQuery + `{}`,
				} {
					if code, raw := taskStateRPC(t, s, d.Token, body); code != http.StatusBadRequest {
						t.Fatalf("selector accepted: %d %s", code, raw)
					}
				}
				return
			}
			switch injury {
			case "stale":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID)
			case "cancel":
				_, err = store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", run.ID)
			case "finalizing":
				_, err = store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", run.ID)
			case "admission":
				_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "native-dependency-request")
			case "engine":
				s.executor.Agents.(*envelopeExecutionEngine).denied = true
			case "helper-assets":
				_, snap, loadErr := store.Load(t.Context(), run.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				bundle := snap.Definitions[run.WorkflowRef].Jobs["accept"].Container.Implementation.Bundle
				root, pathErr := store.HelperBundlePath(bundle)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				name := filepath.Join(root, "helpers/action.py")
				if err = os.Chmod(name, 0600); err == nil {
					err = os.WriteFile(name, []byte("changed"), 0600)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if code, raw := taskStateRPC(t, s, d.Token, helperSourceClosureQuery); code != http.StatusConflict {
				t.Fatalf("changed authority accepted: %d %s", code, raw)
			}
		})
	}
}

func TestHelperSourceClosureRefusesIncompleteAndOversizedProjection(t *testing.T) {
	_, store, run, ctx, ac, capture := sourceClosureEndpoint(t)
	_, snap, err := store.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
	if err != nil {
		t.Fatal(err)
	}
	for _, injury := range []string{"oversized", "no-bundle", "bundle-id", "foreign-origin", "wrong-file", "ordinary", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			owned, _ := json.Marshal(snap)
			var selected Snapshot
			_ = json.Unmarshal(owned, &selected)
			record := capture.Record()
			ctx := ctx
			job := selected.Definitions[run.WorkflowRef].Jobs["accept"]
			switch injury {
			case "oversized":
				record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "too-large", Mode: 0644, Data: []byte(strings.Repeat("x", 800000))}})
			case "no-bundle":
				job.Container.Implementation.Bundle = nil
			case "bundle-id":
				job.Container.Implementation.Bundle.ID = strings.Repeat("a", 64)
			case "foreign-origin":
				job.Container.Implementation.Bundle.OriginID = strings.Repeat("a", 32)
			case "wrong-file":
				job.Container.Implementation.Bundle.Files[0].SHA256 = strings.Repeat("a", 64)
			case "ordinary":
				currentCopy := *current
				currentCopy.OriginalAction.StepID = "foreign"
				if got, err := helperSourceClosure(ctx, &currentCopy, capture, selected); err == nil || got != nil {
					t.Fatal("ordinary action acquired source closure", got, err)
				}
				return
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			var changed *NativePlanCapture
			var err error
			if injury == "oversized" {
				changed, err = CaptureNativePlan(t.Context(), record.Sources, record.Selection)
			} else {
				changed, err = RestoreNativePlan(t.Context(), record)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := helperSourceClosure(ctx, current, changed, selected); err == nil || got != nil {
				t.Fatal("incomplete closure was promoted", got, err)
			}
		})
	}
}
