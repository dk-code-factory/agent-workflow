package workflows

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"testing"
)

// Literal original constructor oracle at actual parent51622.
func originalOpaqueConstructor51622(ctx context.Context, sources []NativePlanSource, options ...NativePlanSelection) (*NativePlanCapture, error) {
	selection, err := nativePlanSelection(options)
	if err != nil {
		return nil, err
	}
	if len(sources) > MaxHelperFiles {
		return nil, fmt.Errorf("invalid_sources")
	}
	sources = append([]NativePlanSource(nil), sources...)
	inputs := make([]AssetInput, len(sources))
	var total int64
	for i, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if int64(len(source.Input.Data)) > MaxHelperBytes-total {
			return nil, fmt.Errorf("invalid_sources")
		}
		total += int64(len(source.Input.Data))
		if source.Classification != "nonsecret" {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		if nativePlanCredentialMaterial([]string{source.Input.Path, string(source.Input.Data)}) {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		inputs[i] = source.Input
		inputs[i].Data = append([]byte(nil), source.Input.Data...)
		sources[i].Input = inputs[i]
	}
	bundle, files, _, err := describeAssetSource(ctx, inputs)
	if err != nil {
		return nil, nativePlanCaptureError(err)
	}
	return &NativePlanCapture{sources: sources, selection: selection, bundle: bundle, files: files}, nil
}

type opaqueStepContext struct {
	context.Context
	calls, stop int
}

func (c *opaqueStepContext) Err() error {
	c.calls++
	if c.stop > 0 && c.calls == c.stop {
		return context.Canceled
	}
	return c.Context.Err()
}

func TestOpaqueOwnedCaptureConstructorMatchesIndependentOriginal(t *testing.T) {
	fixtures := []func() []NativePlanSource{
		capturedClosureFixture,
		func() []NativePlanSource { return nil },
		func() []NativePlanSource {
			return []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "empty", Mode: 0600}}}
		},
		func() []NativePlanSource {
			return []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "folder", Mode: fs.ModeDir | 0700}}}
		},
	}
	for i, fixture := range fixtures {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			input := fixture()
			a := &opaqueStepContext{Context: t.Context()}
			b := &opaqueStepContext{Context: t.Context()}
			old, err := originalOpaqueConstructor51622(a, input)
			got, other := CaptureNativePlan(b, input)
			if err != nil || other != nil || !reflect.DeepEqual(old.Record(), got.Record()) || a.calls != b.calls {
				t.Fatal("constructor or original observation sequence changed", err, other, a.calls, b.calls)
			}
			for stop := 1; stop <= a.calls; stop++ {
				old, err := originalOpaqueConstructor51622(&opaqueStepContext{Context: t.Context(), stop: stop}, input)
				got, other := CaptureNativePlan(&opaqueStepContext{Context: t.Context(), stop: stop}, input)
				if old != nil || got != nil || !errors.Is(err, context.Canceled) || !errors.Is(other, context.Canceled) {
					t.Fatal("constructor cancellation observation changed", stop, err, other)
				}
			}
		})
	}
}

func TestOpaqueOwnedCaptureSourcePreflightBeforeSelection(t *testing.T) {
	for _, variant := range []string{"classification", "count", "bytes"} {
		c, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
		if err != nil {
			t.Fatal(err)
		}
		c.selection.Classification = "secret"
		expect := "source_limit"
		switch variant {
		case "classification":
			c.sources[0].Classification = "secret"
			expect = "source_identity_unverified"
		case "count":
			c.sources = make([]NativePlanSource, MaxHelperFiles+1)
		case "bytes":
			c.sources[0].Input.Data = make([]byte, MaxHelperBytes+1)
		}
		if got, err := c.RevalidateOwned(t.Context()); got != nil || err == nil || err.Error() != expect {
			t.Fatal("selection changed original source-preflight precedence", variant, err)
		}
	}
}

func TestOpaqueOwnedCaptureRepeatsChecksAndKeepsExportsDetached(t *testing.T) {
	sources := capturedClosureFixture()
	selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"object": map[string]any{"name": "original"}}, Workspace: "/owned"}
	c, err := CaptureNativePlan(t.Context(), sources, selection)
	if err != nil {
		t.Fatal(err)
	}
	before := c.Record()
	var observations int
	for pass := 0; pass < 2; pass++ {
		ctx := &opaqueStepContext{Context: t.Context()}
		got, err := c.RevalidateOwned(ctx)
		if err != nil || got == c || got.bundle == c.bundle || !reflect.DeepEqual(before, got.Record()) {
			t.Fatal("opaque result changed or retained a prior observation", err)
		}
		if ctx.calls != 2*len(sources)+2 {
			t.Fatal("fresh constructor/descriptor observations missing", ctx.calls)
		}
		if pass > 0 && observations != ctx.calls {
			t.Fatal("second call skipped fresh checks")
		}
		observations = ctx.calls
		exported := got.Record()
		exported.Sources[0].Input.Data[0] ^= 1
		exported.Selection.Inputs["object"].(map[string]any)["name"] = "foreign"
		view := got.Selection()
		view.Inputs["object"].(map[string]any)["name"] = "foreign"
		manifest := got.SourceManifest()
		manifest.Entries[0].Path = "foreign"
		paths := got.SourcePaths()
		if len(paths) != len(before.Sources) {
			t.Fatal("lost source order")
		}
		for i, path := range paths {
			if path != before.Sources[i].Input.Path {
				t.Fatal("sorted original source order")
			}
		}
		paths[0] = "foreign"
		file, _ := got.ReadFile("workflows/main.yml")
		file[0] ^= 1
		if !reflect.DeepEqual(before, c.Record()) || !reflect.DeepEqual(before, got.Record()) {
			t.Fatal("owning export exposed shared private bytes")
		}
	}
	sources[0].Input.Data[0] ^= 1
	selection.Inputs["object"].(map[string]any)["name"] = "foreign"
	if !reflect.DeepEqual(before, c.Record()) {
		t.Fatal("constructor input remained aliased")
	}
}

func TestOpaqueOwnedCaptureFreshBytesMetadataAndCancellationRefuse(t *testing.T) {
	for _, variant := range []string{"bytes", "last-bytes", "mode", "path", "duplicate", "classification", "credential", "file-map", "extra-map", "manifest", "version", "directory-bytes", "invalid-mode", "count", "selection"} {
		t.Run(variant, func(t *testing.T) {
			c, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
			if err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "bytes":
				c.sources[0].Input.Data[0] ^= 1
			case "last-bytes":
				c.sources[len(c.sources)-1].Input.Data[0] ^= 1
			case "mode":
				c.sources[0].Input.Mode ^= 0100
			case "path":
				c.sources[0].Input.Path = "../foreign"
			case "duplicate":
				c.sources[0].Input.Path = c.sources[1].Input.Path
			case "classification":
				c.sources[0].Classification = "secret"
			case "credential":
				c.sources[0].Input.Data = []byte("sk-abcdefghijklmnop")
			case "file-map":
				c.files[c.sources[0].Input.Path] = []byte("foreign")
			case "extra-map":
				c.files["foreign"] = []byte("foreign")
			case "manifest":
				c.bundle.Entries[0].Mode ^= 0100
			case "version":
				c.bundle.Version++
			case "directory-bytes":
				c.sources[0].Input.Mode = fs.ModeDir | 0700
			case "invalid-mode":
				c.sources[0].Input.Mode = fs.ModeSymlink | 0700
			case "count":
				c.sources = make([]NativePlanSource, MaxHelperFiles+1)
			case "selection":
				c.selection.Workspace = "/valid-but-foreign"
			}
			if got, err := c.RevalidateOwned(t.Context()); got != nil || err == nil {
				t.Fatal("fresh opaque validation blessed injured data", variant)
			}
		})
	}
	c, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
	if err != nil {
		t.Fatal(err)
	}
	for stop := 1; stop <= 2*len(c.sources)+2; stop++ {
		got, err := c.RevalidateOwned(&opaqueStepContext{Context: t.Context(), stop: stop})
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatal("lost original cancellation", stop, err)
		}
	}
	for _, c := range []*NativePlanCapture{nil, {}} {
		if got, err := c.RevalidateOwned(t.Context()); got != nil || err == nil {
			t.Fatal("unconstructed capture admitted")
		}
	}
}

func TestOpaqueOwnedCaptureConcurrentIndependentGraphs(t *testing.T) {
	c, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
	if err != nil {
		t.Fatal(err)
	}
	before := c.Record()
	for i := 0; i < 4; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			got, err := c.RevalidateOwned(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			plan, err := got.Inspect(t.Context(), "workflows/main.yml")
			if err != nil || plan == nil {
				t.Fatal(err)
			}
			view := got.Record()
			view.Sources[0].Input.Data[0] ^= 1
			if !reflect.DeepEqual(before, c.Record()) {
				t.Fatal("concurrent export changed original capture")
			}
		})
	}
}
