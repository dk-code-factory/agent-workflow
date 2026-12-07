package workflows

import (
	"context"
	"errors"
	"fmt"
	"path"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

func TestNativeCaptureImmutableViewsMatchOriginalAndRemoveSourceCopies(t *testing.T) {
	c := ownedInspectionFixture(t, true)
	before := c.Record()
	ownedInspectionEqual(t, c.originalDetachedInspection7dca, c.inspectWithInputs, t.Context(), t.Context())
	measure := func(f ownedInspectionCall) uint64 {
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		plan, inputs, err := ownedInspectionRun(t.Context(), f)
		runtime.ReadMemStats(&b)
		if err != nil {
			t.Fatal(err)
		}
		runtime.KeepAlive(plan)
		runtime.KeepAlive(inputs)
		return b.TotalAlloc - a.TotalAlloc
	}
	oldBytes, newBytes := measure(c.originalDetachedInspection7dca), measure(c.inspectWithInputs)
	if oldBytes < newBytes+(3<<20) {
		t.Fatalf("source copy remains: old=%d new=%d", oldBytes, newBytes)
	}
	t.Logf("pure same4MiB source old_alloc_bytes=%d new_alloc_bytes=%d; no workflow latency claim", oldBytes, newBytes)
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("capture changed")
	}
}

func TestNativeCaptureImmutableViewsKeepAllPublicExportsDetached(t *testing.T) {
	c, _, _, _ := compactSelectedSnapshotFixture(t, 1)
	before := c.Record()
	old, oi, oe := ownedInspectionRun(t.Context(), c.originalDetachedInspection7dca)
	got, gi, ge := ownedInspectionRun(t.Context(), c.inspectWithInputs)
	if oe != nil || ge != nil || !reflect.DeepEqual(old, got) || !reflect.DeepEqual(oi, gi) {
		t.Fatal("complete skill graph differs", oe, ge)
	}
	got.Sources.Entries[0].SHA256 = "foreign"
	for _, task := range got.Tasks {
		if task.Definition != nil {
			task.Definition.Bytes = "foreign"
		}
		if task.Skill != nil {
			task.Skill.Binding.SourceDigest = "foreign"
			if task.Skill.Binding.Assets != nil {
				task.Skill.Binding.Assets.ID = "foreign"
			}
		}
	}
	record := c.Record()
	record.Sources[0].Input.Data[0] = '!'
	read, _ := c.ReadFile(c.sources[0].Input.Path)
	if len(read) > 0 {
		read[0] = '!'
	}
	manifest := c.SourceManifest()
	manifest.Entries[0].Path = "foreign"
	selection := c.Selection()
	selection.Workspace = "/foreign"
	ownedInspectionEqual(t, c.originalDetachedInspection7dca, c.inspectWithInputs, t.Context(), t.Context())
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("public byte/control export aliases immutable capture")
	}
}

func TestNativeCaptureImmutableViewsPackageSubsetAndCancellation(t *testing.T) {
	c := ownedInspectionFixture(t, true)
	entries := []AssetInput{c.sources[1].Input, c.sources[0].Input}
	var paths []string
	for _, input := range entries {
		paths = append(paths, input.Path)
	}
	pkg := packageSourceFixture(entries)
	c.selection.Envelope = &NativePlanEnvelope{Version: 1, Package: &NativePlanPackage{Binding: pkg.Binding, Paths: paths}}
	want, we := c.originalDetachedPackage7dca(t.Context())
	got, ge := c.packageSource(t.Context())
	if we != nil || ge != nil || !reflect.DeepEqual(want, got) {
		t.Fatal("package subset differs", we, ge)
	}
	for _, at := range []int{1, 2, 3} {
		a, b := &ownedInspectionContext{Context: t.Context(), cancelAt: at}, &ownedInspectionContext{Context: t.Context(), cancelAt: at}
		_, we = c.originalDetachedPackage7dca(a)
		_, ge = c.packageSource(b)
		if !errors.Is(we, context.Canceled) || !errors.Is(ge, context.Canceled) || a.calls != b.calls {
			t.Fatal("package cancellation differs", at, we, ge, a.calls, b.calls)
		}
	}
	for _, injury := range []string{"digest", "missing", "duplicate", "too-many-paths", "too-many-bytes"} {
		saved := *c.selection.Envelope.Package
		saved.Paths = append([]string(nil), saved.Paths...)
		switch injury {
		case "digest":
			c.selection.Envelope.Package.Binding.Digest = strings.Repeat("a", 64)
		case "missing":
			c.selection.Envelope.Package.Paths = append(paths, "missing")
		case "duplicate":
			c.selection.Envelope.Package.Paths = append(paths, paths[0])
		case "too-many-paths":
			c.selection.Envelope.Package.Paths = make([]string, MaxHelperFiles+1)
			for i := range c.selection.Envelope.Package.Paths {
				c.selection.Envelope.Package.Paths[i] = paths[0]
			}
		case "too-many-bytes":
			c.selection.Envelope.Package.Paths = make([]string, 9)
			for i := range c.selection.Envelope.Package.Paths {
				c.selection.Envelope.Package.Paths[i] = "resources/retained.txt"
			}
		}
		_, we = c.originalDetachedPackage7dca(t.Context())
		_, ge = c.packageSource(t.Context())
		if we == nil || ge == nil || we.Error() != ge.Error() {
			t.Fatal("package injury differs", injury, we, ge)
		}
		c.selection.Envelope.Package = &saved
	}
}

func TestNativeCaptureImmutableViewsReentrantCancelAndConcurrentCalls(t *testing.T) {
	c := ownedInspectionFixture(t, false)
	before := c.Record()
	export := c.Record()
	mutate := func() { export.Sources[0].Input.Data[0] = '!'; export.Selection.Workspace = "/foreign" }
	a, b := &ownedInspectionContext{Context: t.Context(), at: 2, mutate: mutate}, &ownedInspectionContext{Context: t.Context(), at: 2, mutate: mutate}
	ownedInspectionEqual(t, c.originalDetachedInspection7dca, c.inspectWithInputs, a, b)
	if a.calls != b.calls {
		t.Fatal("context observation count differs", a.calls, b.calls)
	}
	for _, at := range []int{1, 3, 8} {
		a, b = &ownedInspectionContext{Context: t.Context(), cancelAt: at}, &ownedInspectionContext{Context: t.Context(), cancelAt: at}
		ownedInspectionEqual(t, c.originalDetachedInspection7dca, c.inspectWithInputs, a, b)
		if a.calls != b.calls {
			t.Fatal("cancellation count differs", a.calls, b.calls)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, _, err := ownedInspectionRun(t.Context(), c.inspectWithInputs)
			if err != nil {
				t.Error(err)
				return
			}
			p.Sources.Entries[0].Path = "local"
		}()
	}
	wg.Wait()
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("reentrant/concurrent result changed capture")
	}
}

// Exact7dca producer bodies renamed only; package call substitutions keep the
// full old path independent from the candidate for differential measurement.
func (c *NativePlanCapture) originalDetachedInspection7dca(ctx context.Context, ref string, materialization *nativePlanMaterialization) (*NativePlan, map[string]any, error) {
	if c == nil {
		return nil, nil, fmt.Errorf("invalid_capture_record")
	}
	// Rebuild public views on every call; parsed workflows/tasks never alias the
	// capture. The report's asset entries likewise cannot mutate retained state.
	sources := append([]NativePlanSource(nil), c.sources...)
	inputs := make([]AssetInput, len(sources))
	for i, source := range sources {
		inputs[i] = source.Input
	}
	bundle, files, _, err := describeAssetSource(ctx, inputs)
	if err != nil {
		return nil, nil, nativePlanCaptureError(err)
	}
	selection := c.selection
	materialization.inputValues.allowSecretRefs = selection.Envelope != nil
	canonical, err := CanonicalLocalRef(ref)
	if err != nil || canonical != ref {
		return nil, nil, fmt.Errorf("invalid_workflow_reference")
	}
	validation := newNativePlanValidation(ctx)
	closure, err := nativePlanClosure(ctx, files, ref, validation)
	if err != nil {
		return nil, nil, err
	}
	if err := c.originalDetachedEnvelope7dca(ctx, ref, closure); err != nil {
		return nil, nil, err
	}
	w := closure[ref]
	resolved, err := materialization.inputValues.resolveRootInputs(w.On.WorkflowCall, selection.Inputs)
	if err != nil {
		return nil, nil, err
	}
	if nativePlanCredentialMaterial(resolved) {
		return nil, nil, fmt.Errorf("input_identity_unverified")
	}
	// Build every capture view from these exact owned/hashed bytes, once.
	for i := range sources {
		sources[i].Input.Data = files[sources[i].Input.Path]
	}
	skills, err := capturedOwnedPlanSkills(ctx, w, resolved, sources, selection)
	if err != nil {
		return nil, nil, err
	}
	materialization.validation = validation
	plan, err := nativePlanOccurrences(ctx, closure, files, ref, resolved, selection.Inputs, skills, selection.Workspace, bundle, materialization, selection.Envelope != nil)
	if err == nil && materialization.interruption != nil {
		return nil, nil, materialization.interruption
	}
	return plan, resolved, err
}

func (c *NativePlanCapture) originalDetachedPackage7dca(ctx context.Context) (*PackageSource, error) {
	if c == nil || c.selection.Envelope == nil || c.selection.Envelope.Package == nil {
		return nil, nil
	}
	p := c.selection.Envelope.Package
	source := &PackageSource{Binding: p.Binding}
	for _, name := range p.Paths {
		found := false
		for _, s := range c.sources {
			if s.Input.Path == name {
				source.Entries = append(source.Entries, s.Input)
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("missing_package_source")
		}
	}
	b, _, _, err := describeAssetSource(ctx, source.Entries)
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return nil, err
		}
		return nil, fmt.Errorf("package_identity_changed")
	}
	if b.ID != source.Binding.Digest {
		return nil, fmt.Errorf("package_identity_changed")
	}
	return source, nil
}

func (c *NativePlanCapture) originalDetachedEnvelope7dca(ctx context.Context, entry string, all map[string]*Workflow) error {
	if c.selection.Envelope == nil {
		return nil
	}
	env := c.selection.Envelope
	p, err := c.originalDetachedPackage7dca(ctx)
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return err
		}
		return fmt.Errorf("invalid_package_envelope")
	}
	if p != nil && p.Binding.Workflow != entry {
		return fmt.Errorf("invalid_package_envelope")
	}
	if root := all[entry]; root != nil && root.On.WorkflowCall != nil {
		for name, spec := range root.On.WorkflowCall.Secrets {
			if spec.Required && env.SecretRefs[name] == "" {
				return fmt.Errorf("missing_secret_reference")
			}
		}
	}
	for ref, w := range all {
		for _, j := range w.Jobs {
			switch mapping := j.Secrets.(type) {
			case nil:
			case string:
				if mapping != "inherit" {
					return fmt.Errorf("invalid_secret_mapping")
				}
			case map[string]any:
				for name, value := range mapping {
					text, ok := value.(string)
					if !ok || !wholeExpression(text) {
						return fmt.Errorf("invalid_secret_mapping")
					}
					expression := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, "${{"), "}}"))
					if !strings.HasPrefix(expression, "secrets.") || !idPattern.MatchString(name) || !idPattern.MatchString(strings.TrimPrefix(expression, "secrets.")) {
						return fmt.Errorf("invalid_secret_mapping")
					}
				}
			default:
				return fmt.Errorf("invalid_secret_mapping")
			}
			declarations := []string{}
			if j.Container != nil {
				declarations = append(declarations, j.Container.Files...)
			}
			for _, s := range lifecycleSteps(j.Steps) {
				if s.Uses == "agent/run" && hasChecklist(s) {
					return fmt.Errorf("unsupported_checklist_envelope")
				}
				declarations = append(declarations, s.Files...)
				if IsControllerAction(s.Uses) {
					return fmt.Errorf("unsupported_controller_action_envelope")
				}
				if isApplicationAction(s.Uses) {
					if _, ok := env.ApplicationActions[strings.TrimPrefix(s.Uses, "action/")]; !ok {
						return fmt.Errorf("unbound_application_action")
					}
				}
			}
			for _, declaration := range declarations {
				name, err := assetPath(path.Join(path.Dir(ref), declaration))
				if err != nil {
					return fmt.Errorf("invalid_helper_source")
				}
				found := false
				for key := range c.files {
					if key == name || strings.HasPrefix(key, strings.TrimSuffix(name, "/")+"/") {
						found = true
					}
				}
				if !found {
					return fmt.Errorf("missing_helper_source")
				}
			}
		}
	}
	return nil
}
