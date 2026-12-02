package workflows

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
)

func TestNativeComponentControlsDetachesReturnedSourcesAndRestores(t *testing.T) {
	capture, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
	if err != nil {
		t.Fatal(err)
	}
	before := capture.Record()
	manifest := capture.SourceManifest()
	selected := NativeComponentSelection{Workflow: "workflows/reuse.yml", Job: "review", Step: 1, Classification: "nonsecret"}
	plan, err := capture.InspectComponentControls(t.Context(), "workflows/main.yml", selected)
	if err != nil || len(plan.Tasks) != 1 || plan.Tasks[0].Definition == nil {
		t.Fatal("component inspection failed", plan, err)
	}
	plan.Sources.ID = "caller-mutated"
	plan.Sources.OriginID = "caller-mutated"
	plan.Sources.Entries[0].SHA256 = "caller-mutated"
	plan.Sources.Entries[0].Path = "caller-mutated"
	plan.Sources.Entries = append(plan.Sources.Entries, AssetEntry{Path: "caller-mutated"})
	plan.Tasks[0].Definition.Bytes = "caller-mutated"
	if capture.Identity() != before.Identity || !reflect.DeepEqual(before, capture.Record()) || !reflect.DeepEqual(manifest, capture.SourceManifest()) {
		t.Fatal("returned component view mutated retained capture")
	}
	restored, err := RestoreNativePlan(t.Context(), capture.Record())
	if err != nil || !reflect.DeepEqual(before, restored.Record()) {
		t.Fatal("component result mutation broke record restoration", err)
	}
	for _, actual := range []*NativePlanCapture{capture, restored} {
		again, err := actual.InspectComponentControls(t.Context(), "workflows/main.yml", selected)
		if err != nil || !reflect.DeepEqual(manifest, again.Sources) || again.Tasks[0].Definition.Bytes == "caller-mutated" {
			t.Fatal("component reinspection retained caller mutation", again, err)
		}
	}
}

func TestNativeComponentControlsPreservesActualProducerInterruption(t *testing.T) {
	for _, kind := range []string{"cancel", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				capture, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
				if err != nil {
					t.Fatal(err)
				}
				selected := NativeComponentSelection{Workflow: "workflows/reuse.yml", Job: "review", Step: 1, Classification: "nonsecret"}
				if plan, err := capture.InspectComponentControls(t.Context(), "workflows/main.yml", selected); err != nil || plan.Tasks[0].Definition == nil {
					t.Fatal("fresh producer control failed", plan, err)
				}
				// Reuse the retained-producer regression's instrumentation: end a
				// real context only when the actual catalog renderer checks it.
				ctx := nativePlanProducerEndingContext(t, kind, []string{"renderNativePlanValue", "nativePlanTaskMode"}, 1)
				plan, err := capture.InspectComponentControls(ctx, "workflows/main.yml", selected)
				want := context.Canceled
				if kind == "deadline" {
					want = context.DeadlineExceeded
				}
				if ctx.hits != 1 || !errors.Is(ctx.Context.Err(), want) || !errors.Is(err, want) || plan != nil {
					t.Fatal("actual catalog producer interruption was converted into task diagnostic", ctx.hits, ctx.Context.Err(), plan, err)
				}
				if again, err := capture.InspectComponentControls(t.Context(), "workflows/main.yml", selected); err != nil || again.Tasks[0].Definition == nil {
					t.Fatal("fresh retry after pure interruption failed", again, err)
				}
			})
		})
	}
}
