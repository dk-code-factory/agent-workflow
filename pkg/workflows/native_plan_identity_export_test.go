package workflows

import (
	"fmt"
	"strings"
	"testing"
)

var nativePlanIdentityExportSink string

// This accessor-only fixture has the attained Read source count and a fixed
// 4 MiB payload, without inspecting or executing a workflow or using storage.
func nativePlanIdentityExportCapture(t *testing.T) (*NativePlanCapture, []NativePlanSource, NativePlanSelection) {
	t.Helper()
	sources := make([]NativePlanSource, 321)
	for i := range sources {
		sources[i] = NativePlanSource{Classification: "nonsecret", Input: AssetInput{
			Path: fmt.Sprintf("resources/item-%03d.txt", i), Mode: 0644, Data: []byte("original source\n"),
		}}
	}
	sources[0].Input.Data = []byte(strings.Repeat("x", 4<<20))
	selection := NativePlanSelection{Classification: "nonsecret", Workspace: "/identity-export-fixture",
		Inputs: map[string]any{"exact": "original", "nested": map[string]any{"value": "retained"}}}
	capture, err := CaptureNativePlan(t.Context(), sources, selection)
	if err != nil {
		t.Fatal(err)
	}
	return capture, sources, selection
}

func TestNativePlanIdentityExportMatchesDetachedRecordWithoutSourceCopies(t *testing.T) {
	capture, _, _ := nativePlanIdentityExportCapture(t)
	want := capture.Record().Identity
	if got := capture.Identity(); got != want || got == "" {
		t.Fatal("direct identity differs from the detached record", got, want)
	}
	// Each fixed measurement performs the documented warmup plus one measured
	// accessor call. No adaptive benchmark, elapsed-time assertion or GC loop.
	exported := testing.AllocsPerRun(1, func() { nativePlanIdentityExportSink = capture.Record().Identity })
	if nativePlanIdentityExportSink != want {
		t.Fatal("export identity changed")
	}
	direct := testing.AllocsPerRun(1, func() { nativePlanIdentityExportSink = capture.Identity() })
	if nativePlanIdentityExportSink != want || direct >= exported {
		t.Fatal("direct identity did not avoid detached export allocations", direct, exported)
	}
	t.Logf("321 owned source entries / 4 MiB payload: Record identity %.0f allocations, direct identity %.0f; accessor mechanism only, no workflow latency claim", exported, direct)
}

func TestNativePlanIdentityExportPreservesCaptureAliasAndChangedInputFences(t *testing.T) {
	capture, sources, selection := nativePlanIdentityExportCapture(t)
	want := capture.Identity()
	view := capture.Record()
	sources[0].Input.Data[0] = '!'
	selection.Inputs["exact"] = "caller mutation"
	selection.Inputs["nested"].(map[string]any)["value"] = "caller nested mutation"
	view.Sources[0].Input.Data[0] = '?'
	view.Selection.Inputs["exact"] = "export mutation"
	view.Selection.Inputs["nested"].(map[string]any)["value"] = "export nested mutation"
	if capture.Identity() != want || capture.Record().Identity != want {
		t.Fatal("caller or exported aliases changed the immutable capture")
	}
	for _, change := range []string{"bytes", "mode", "selection"} {
		t.Run(change, func(t *testing.T) {
			record := capture.Record()
			switch change {
			case "bytes":
				record.Sources[0].Input.Data[0] = '!'
			case "mode":
				record.Sources[0].Input.Mode = 0755
			case "selection":
				record.Selection.Inputs["exact"] = "changed"
			}
			changed, err := CaptureNativePlan(t.Context(), record.Sources, record.Selection)
			if err != nil {
				t.Fatal(err)
			}
			if changed.Identity() == want || changed.Record().Identity != changed.Identity() || capture.Identity() != want {
				t.Fatal("changed capture lost its identity distinction or mutated the original")
			}
		})
	}
	var absent *NativePlanCapture
	if absent.Identity() != absent.Record().Identity || absent.Identity() != "" {
		t.Fatal("nil accessor and record semantics differ")
	}
}
