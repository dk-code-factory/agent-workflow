package workflows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// legacyOwnedInspection is the exact037a inspector body, with only its method
// name changed. It retains the old owning Record export as a differential oracle.
func (c *NativePlanCapture) legacyOwnedInspection(ctx context.Context, ref string, materialization *nativePlanMaterialization) (*NativePlan, map[string]any, error) {
	if c == nil {
		return nil, nil, fmt.Errorf("invalid_capture_record")
	}
	// Rebuild public views on every call; parsed workflows/tasks never alias the
	// capture. The report's asset entries likewise cannot mutate retained state.
	sources := c.Record().Sources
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
	if err := c.validateEnvelope(ctx, ref, closure); err != nil {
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

type ownedInspectionCall func(context.Context, string, *nativePlanMaterialization) (*NativePlan, map[string]any, error)

type ownedInspectionContext struct {
	context.Context
	calls    int
	at       int
	cancelAt int
	mutate   func()
}

func (c *ownedInspectionContext) Err() error {
	c.calls++
	if c.calls == c.at && c.mutate != nil {
		c.mutate()
	}
	if c.cancelAt > 0 && c.calls >= c.cancelAt {
		return context.Canceled
	}
	return c.Context.Err()
}

func ownedInspectionFixture(t *testing.T, large bool) *NativePlanCapture {
	t.Helper()
	sources := capturedClosureFixture()
	if large {
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "resources/retained.txt", Mode: 0644, Data: bytes.Repeat([]byte("r"), 4<<20)}})
	}
	c, err := CaptureNativePlan(t.Context(), sources, NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"nested": map[string]any{"value": "retained"}}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func ownedInspectionRun(ctx context.Context, f ownedInspectionCall) (*NativePlan, map[string]any, error) {
	return f(ctx, "workflows/main.yml", newNativePlanMaterialization(ctx))
}
func ownedInspectionEqual(t *testing.T, old, current ownedInspectionCall, oldCtx, currentCtx context.Context) {
	t.Helper()
	want, wi, we := ownedInspectionRun(oldCtx, old)
	got, gi, ge := ownedInspectionRun(currentCtx, current)
	if (we == nil) != (ge == nil) || we != nil && we.Error() != ge.Error() || !reflect.DeepEqual(want, got) || !reflect.DeepEqual(wi, gi) {
		t.Fatal("inspection output/input/error differs", we, ge)
	}
}

func TestNativeOwnedInspectionSourceSizedAllocationAndCompleteOutput(t *testing.T) {
	c := ownedInspectionFixture(t, true)
	before := c.Record()
	ownedInspectionEqual(t, c.legacyOwnedInspection, c.inspectWithInputs, t.Context(), t.Context())
	for _, f := range []ownedInspectionCall{c.legacyOwnedInspection, c.inspectWithInputs} {
		_, _, err := ownedInspectionRun(t.Context(), f)
		if err != nil {
			t.Fatal(err)
		}
	}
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
	oldBytes, newBytes := measure(c.legacyOwnedInspection), measure(c.inspectWithInputs)
	if oldBytes < newBytes+(3<<20) {
		t.Fatalf("did not remove source-sized copy: old=%d new=%d", oldBytes, newBytes)
	}
	counts := func(f ownedInspectionCall) float64 {
		return testing.AllocsPerRun(1, func() {
			if _, _, err := ownedInspectionRun(t.Context(), f); err != nil {
				t.Fatal(err)
			}
		})
	}
	oldCount, newCount := counts(c.legacyOwnedInspection), counts(c.inspectWithInputs)
	t.Logf("same4MiB capture: old_bytes=%d new_bytes=%d old_allocs=%.0f new_allocs=%.0f; no runtime latency assertion", oldBytes, newBytes, oldCount, newCount)
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("inspection changed capture")
	}
}

func TestNativeOwnedInspectionDetachedViewsAndReentrantContext(t *testing.T) {
	c := ownedInspectionFixture(t, false)
	before := c.Record()
	exported := c.Record()
	data, _ := c.ReadFile("workflows/main.yml")
	mutate := func() {
		exported.Sources[0].Input.Data[0] = '!'
		exported.Selection.Inputs["nested"].(map[string]any)["value"] = "changed"
		data[0] = '!'
	}
	a, b := &ownedInspectionContext{Context: t.Context(), at: 2, mutate: mutate}, &ownedInspectionContext{Context: t.Context(), at: 2, mutate: mutate}
	ownedInspectionEqual(t, c.legacyOwnedInspection, c.inspectWithInputs, a, b)
	if a.calls != b.calls {
		t.Fatal("context observation order changed", a.calls, b.calls)
	}
	plan, _, err := ownedInspectionRun(t.Context(), c.inspectWithInputs)
	if err != nil {
		t.Fatal(err)
	}
	plan.Sources.Entries[0].SHA256 = "changed"
	plan.Tasks[0].Definition.Bytes = "changed"
	ownedInspectionEqual(t, c.legacyOwnedInspection, c.inspectWithInputs, t.Context(), t.Context())
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("exported view mutated capture")
	}
}

func TestNativeOwnedInspectionSkillViewsRemainDetached(t *testing.T) {
	c, _, _, _ := compactSelectedSnapshotFixture(t, 1)
	before := c.Record()
	ownedInspectionEqual(t, c.legacyOwnedInspection, c.inspectWithInputs, t.Context(), t.Context())
	plan, _, err := ownedInspectionRun(t.Context(), c.inspectWithInputs)
	if err != nil {
		t.Fatal(err)
	}
	plan.Sources.Entries[0].Mode = 0777
	for _, task := range plan.Tasks {
		if task.Skill != nil {
			task.Skill.Binding.SourceDigest = "changed"
		}
	}
	ownedInspectionEqual(t, c.legacyOwnedInspection, c.inspectWithInputs, t.Context(), t.Context())
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("skill view mutated capture")
	}
}

func TestNativeOwnedInspectionCancellationAndSourceInjuries(t *testing.T) {
	c := ownedInspectionFixture(t, false)
	for _, at := range []int{1, 3, 8} {
		t.Run(string(rune('0'+at)), func(t *testing.T) {
			a, b := &ownedInspectionContext{Context: t.Context(), cancelAt: at}, &ownedInspectionContext{Context: t.Context(), cancelAt: at}
			ownedInspectionEqual(t, c.legacyOwnedInspection, c.inspectWithInputs, a, b)
			p, _, err := ownedInspectionRun(&ownedInspectionContext{Context: t.Context(), cancelAt: at}, c.inspectWithInputs)
			if p != nil || !errors.Is(err, context.Canceled) {
				t.Fatal("canceled inspection returned partial", err)
			}
			if a.calls != b.calls {
				t.Fatal("cancellation observation order changed", a.calls, b.calls)
			}
		})
	}
	for _, injury := range []string{"path", "duplicate", "mode", "collision", "classification", "credential", "inputs", "missing", "malformed"} {
		t.Run(injury, func(t *testing.T) {
			sources := capturedClosureFixture()
			selection := NativePlanSelection{}
			switch injury {
			case "path":
				sources[0].Input.Path = "../escape"
			case "duplicate":
				sources = append(sources, sources[0])
			case "mode":
				sources[0].Input.Mode = 02000
			case "collision":
				sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows", Mode: 0644, Data: []byte("file")}})
			case "classification":
				sources[0].Classification = "secret"
			case "credential":
				sources[0].Input.Data = []byte("sk-ant-" + strings.Repeat("x", 24))
			case "inputs":
				selection = NativePlanSelection{Classification: "secret", Inputs: map[string]any{"token": "secret"}}
			case "missing":
				for i := range sources {
					if sources[i].Input.Path == "workflows/main.yml" {
						sources[i].Input.Data = []byte("jobs: {call: {uses: workflows/missing.yml}}")
					}
				}
			case "malformed":
				for i := range sources {
					if sources[i].Input.Path == "workflows/reuse.yml" {
						sources[i].Input.Data = []byte("jobs: [broken")
					}
				}
			}
			got, err := CaptureNativePlan(t.Context(), sources, selection)
			if err != nil {
				return
			} // unchanged owning constructor is the refusal boundary.
			ownedInspectionEqual(t, got.legacyOwnedInspection, got.inspectWithInputs, t.Context(), t.Context())
			plan, _, err := ownedInspectionRun(t.Context(), got.inspectWithInputs)
			if err == nil || plan != nil {
				t.Fatal("invalid source inspection admitted")
			}
		})
	}
}

func TestNativeOwnedInspectionConcurrentAndFreshCalls(t *testing.T) {
	c := ownedInspectionFixture(t, false)
	before := c.Record()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			plan, _, err := ownedInspectionRun(t.Context(), c.inspectWithInputs)
			if err != nil {
				t.Error(err)
				return
			}
			plan.Sources.Entries[0].SHA256 = "local"
			plan.Tasks[0].Definition.Bytes = "local"
		}()
	}
	wg.Wait()
	ownedInspectionEqual(t, c.legacyOwnedInspection, c.inspectWithInputs, t.Context(), t.Context())
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("concurrent inspection changed capture")
	}
}
