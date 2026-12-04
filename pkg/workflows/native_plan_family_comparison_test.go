package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type familyJSONCallback struct {
	calls  *[]string
	name   string
	raw    string
	err    error
	effect func()
}

func (v familyJSONCallback) MarshalJSON() ([]byte, error) {
	*v.calls = append(*v.calls, v.name)
	if v.effect != nil {
		v.effect()
	}
	return []byte(v.raw), v.err
}

func TestNativePlanFamilyComparisonOracle(t *testing.T) {
	cases := []struct {
		name        string
		left, right any
	}{
		{"null", nil, nil}, {"typednil", (*string)(nil), nil}, {"empty-array", []any{}, nil},
		{"empty-object", map[string]any{}, map[string]any{}},
		{"numbers", json.Number("9007199254740993"), json.Number("9007199254740993.0")},
		{"exponent", json.Number("1e999999999"), json.Number("10e999999998")},
		{"invalid-number", json.Number("invalid"), true},
		{"invalid-raw", json.RawMessage(`{"a":`), nil},
		{"trailing-raw", json.RawMessage(`{} true`), nil},
		{"object", map[string]any{"x": []any{true, nil, json.Number("-0")}}, map[string]any{"x": []any{true, nil, 0}}},
		{"different", map[string]any{"a": 1}, map[string]any{"a": 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c nativePlanFamilyComparison
			for i := 0; i < 3; i++ {
				if got, want := c.equal(tc.left, tc.right), originalFamilyComparison873(tc.left, tc.right); got != want {
					t.Fatalf("iteration%d: %v != %v", i, got, want)
				}
			}
		})
	}
}

func TestNativePlanFamilyComparisonCallbacks(t *testing.T) {
	for _, mode := range []string{"success", "left-error", "left-invalid", "right-error", "right-invalid", "right-mutates-left"} {
		t.Run(mode, func(t *testing.T) {
			run := func(optimized bool) ([]bool, []string) {
				var calls []string
				var c nativePlanFamilyComparison
				value := 1
				left := familyJSONCallback{calls: &calls, name: "left", raw: `1`}
				right := familyJSONCallback{calls: &calls, name: "right", raw: `1`}
				switch mode {
				case "left-error":
					left.err = errors.New("left")
				case "left-invalid":
					left.raw = `1 2`
				case "right-error":
					right.err = errors.New("right")
				case "right-invalid":
					right.raw = `{`
				case "right-mutates-left":
					right.effect = func() { value++; left.raw = fmt.Sprint(value) }
				}
				var results []bool
				for i := 0; i < 3; i++ {
					if optimized {
						results = append(results, c.equal(left, right))
					} else {
						results = append(results, originalFamilyComparison873(left, right))
					}
				}
				return results, calls
			}
			a, ac := run(false)
			b, bc := run(true)
			if !reflect.DeepEqual(a, b) || !reflect.DeepEqual(ac, bc) {
				t.Fatalf("results/callback order differ: %v %v / %v %v", a, ac, b, bc)
			}
		})
	}
	t.Run("mutable-alias", func(t *testing.T) {
		left := map[string]any{"n": 1}
		var c nativePlanFamilyComparison
		if !c.equal(left, map[string]any{"n": 1}) {
			t.Fatal("initial")
		}
		left["n"] = 2
		if c.equal(left, map[string]any{"n": 1}) || !c.equal(left, map[string]any{"n": 2}) {
			t.Fatal("stale left parse")
		}
	})
	t.Run("unexposed-parse", func(t *testing.T) {
		left := map[string]any{"a": []any{1}}
		var c nativePlanFamilyComparison
		if !c.equal(left, left) {
			t.Fatal("initial")
		}
		left["a"].([]any)[0] = 2
		if c.parsed.(map[string]any)["a"].([]any)[0] != json.Number("1") {
			t.Fatal("parse aliases mutable input")
		}
	})
}

func TestNativePlanFamilyComparisonBoundsAndFrames(t *testing.T) {
	for _, n := range []int{maxNativePlanComparisonBytes - 2, maxNativePlanComparisonBytes - 1} {
		t.Run(fmt.Sprint("bytes-", n), func(t *testing.T) {
			value := strings.Repeat("x", n)
			var c nativePlanFamilyComparison
			if !c.equal(value, value) {
				t.Fatal("value differs")
			}
			if (c.left != nil) != (n+2 <= maxNativePlanComparisonBytes) {
				t.Fatal("byte bound")
			}
		})
	}
	for _, n := range []int{maxNativePlanComparisonEntries - 1, maxNativePlanComparisonEntries} {
		t.Run(fmt.Sprint("entries-", n), func(t *testing.T) {
			value := make([]any, n)
			var c nativePlanFamilyComparison
			if !c.equal(value, value) {
				t.Fatal("value differs")
			}
			if (c.left != nil) != (n+1 <= maxNativePlanComparisonEntries) {
				t.Fatal("entry bound")
			}
		})
	}
	t.Run("depth", func(t *testing.T) {
		var value any = nil
		for i := 0; i < 129; i++ {
			value = []any{value}
		}
		var c nativePlanFamilyComparison
		if !c.equal(value, value) || c.left != nil {
			t.Fatal("depth bound changed equality")
		}
	})
	t.Run("clear-error", func(t *testing.T) {
		var c nativePlanFamilyComparison
		c.equal(1, 1)
		if c.equal(json.Number("bad"), 1) || c.left != nil || c.parsed != nil {
			t.Fatal("failed left retained state")
		}
	})
	t.Run("public-exposure-clears-frame", func(t *testing.T) {
		var first nativePlanFamilyComparison
		first.equal(map[string]any{"x": 1}, nil)
		member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
		member.family = &first
		custom := NativePlanVerifierFunc(func(_ context.Context, _ *NativePlanCapture, _ json.RawMessage, _ Run, _ Snapshot) error {
			if first.left != nil || first.parsed != nil || member.canonical != nil || member.weight.definitions != nil || member.family != nil {
				t.Fatal("state survived callback exposure")
			}
			return nil
		})
		if err := verifyNativePlanRetained(t.Context(), custom, nil, nil, member.run, member.snapshot, member); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNativeSnapshotWeightDebitOracle(t *testing.T) {
	snap := compactSnapshotFixture(t)
	defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
	if err != nil {
		t.Fatal(err)
	}
	var proof nativeSnapshotWeightDebit
	budget := int64(maxNativeSnapshotBytes)
	if !proof.consume(defs, &budget) || proof.definitions != defs || proof.debit != maxNativeSnapshotBytes-budget {
		t.Fatal("missing exact debit")
	}
	for _, n := range []int64{0, 31, 32, proof.debit - 1, proof.debit, proof.debit + 1, maxNativeSnapshotBytes} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			oldRemaining, remaining := n, n
			want := originalSnapshotWeight553(reflect.ValueOf(legacyEffortSnapshotGraph(defs)), &oldRemaining, 0)
			got := proof.consume(defs, &remaining)
			if want != got || (want && oldRemaining != remaining) {
				t.Fatalf("(%v,%d) != (%v,%d)", want, oldRemaining, got, remaining)
			}
			// Failed map walks may visit keys in different order; public observable
			// rejection is identical. Exact partial budget is compared on ordered graphs below.
		})
	}
	t.Run("different-pointer", func(t *testing.T) {
		other := *defs
		budget := int64(maxNativeSnapshotBytes)
		if !proof.consume(&other, &budget) || proof.definitions != &other {
			t.Fatal("pointer mismatch did not take fresh walk")
		}
	})
	for _, name := range []string{"typed-nil-encoder", "encoder", "asset", "raw", "depth", "ordered-budget"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			var value any
			switch name {
			case "typed-nil-encoder":
				value = (*snapshotPointerJSONTrap)(nil)
			case "encoder":
				value = checkpointJSONEncoderTrap{calls: &calls}
			case "asset":
				value = AssetBundle{nativePlanAssets: &nativePlanAssetView{}}
			case "raw":
				value = json.RawMessage(`{"n":1}`)
			case "depth":
				for i := 0; i < 129; i++ {
					value = []any{value}
				}
			case "ordered-budget":
				value = []any{strings.Repeat("x", 64)}
			}
			d := &nativeSnapshotDefinitions{Workflows: map[string]*nativeSnapshotWorkflow{"x": {Workflow: &Workflow{}, Jobs: map[string]nativeSnapshotJob{"j": {Steps: []nativeSnapshotStep{{Step: Step{With: map[string]any{"v": value}}}}}}}}}
			for _, allowance := range []int64{31, 32, 1024, maxNativeSnapshotBytes} {
				var p nativeSnapshotWeightDebit
				oldRemaining, remaining := allowance, allowance
				want := originalSnapshotWeight553(reflect.ValueOf(d), &oldRemaining, 0)
				got := p.consume(d, &remaining)
				if want != got || want && oldRemaining != remaining {
					t.Fatal("fallback weight differs")
				}
				if !got && p.definitions != nil {
					t.Fatal("failure certified")
				}
			}
			if calls != 0 {
				t.Fatal("weight invoked encoder")
			}
		})
	}
}

func TestNativeSnapshotWeightDebitSerialization(t *testing.T) {
	member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
	if member.weight.definitions != member.canonical || member.weight.debit <= 0 {
		t.Fatal("checkpoint did not carry original pointer walk")
	}
	for _, name := range []string{"ordinary", "html-number", "envelope-refusal", "envelope-encoder"} {
		t.Run(name, func(t *testing.T) {
			snap := member.snapshot
			calls := 0
			switch name {
			case "html-number":
				snap.Inputs = map[string]any{"<>&\u2028": json.Number("9007199254740993")}
			case "envelope-refusal":
				snap.Inputs = map[string]any{"x": strings.Repeat("x", maxNativeSnapshotBytes/6)}
			case "envelope-encoder":
				snap.Inputs = map[string]any{"x": checkpointJSONEncoderTrap{calls: &calls}}
			}
			old, oldErr := originalFamilyMarshal873(snap, member.canonical)
			got, err := snap.marshalNativeJSONWeighted(member.canonical, &member.weight)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(old, got) {
				t.Fatal("encoding differs")
			}
			if calls != 0 {
				t.Fatal("encoder ran before refusal")
			}
		})
	}
	old, err := originalRetainedOccurrence873(member.run, member.snapshot)
	got, gotErr := nativePlanOccurrenceBytesWeighted(member.run, member.snapshot, member.canonical, &member.weight)
	snapshotDispatchErrors(t, err, gotErr)
	if !bytes.Equal(old, got) {
		t.Fatal("occurrence differs")
	}
	c := retainedCheckpointFixture(t, compactSnapshotFixture(t))
	c.snapshot = appendCheckpointField(c.snapshot, `"unknown":1`)
	var retained *nativePlanRetainedCheckpoint
	_, _, err = decodeNativePlanCheckpointRetained(c.record, c.snapshot, c.generation, c.owner, true, &retained)
	if err == nil || retained != nil {
		t.Fatal("failed decode retained weight")
	}
}

// The wrapper observes private family-frame lifetime, but delegates every
// actual comparison to the existing fixture engine. It invents no successful
// verification, prepared projection, admission, stored row or witness.
type familyFrameObservedEngine struct {
	*envelopeExecutionEngine
	observer *familyFrameObservedVerifier
}

func (e *familyFrameObservedEngine) PrepareNativePlanVerification(context.Context, *NativePlanCapture, json.RawMessage, string) (NativePlanVerifier, error) {
	e.observer.mu.Lock()
	e.observer.groups = append(e.observer.groups, nil)
	e.observer.mu.Unlock()
	return e.observer, nil
}

type familyFrameObservation struct {
	frame *nativePlanFamilyComparison
	empty bool
	id    string
}
type familyFrameObservedVerifier struct {
	engine *envelopeExecutionEngine
	mu     sync.Mutex
	groups [][]familyFrameObservation
}

func (v *familyFrameObservedVerifier) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	return v.engine.VerifyNativePlan(ctx, c, raw, run, snap)
}
func (v *familyFrameObservedVerifier) verifyNativePlanRetained(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, member *nativePlanRetainedCheckpoint) error {
	frame := member.family
	v.mu.Lock()
	if n := len(v.groups); n > 0 {
		v.groups[n-1] = append(v.groups[n-1], familyFrameObservation{frame: frame, empty: frame != nil && frame.left == nil && frame.parsed == nil, id: member.run.ID})
	}
	v.mu.Unlock()
	// This is an arbitrary public fixture callback. Use the production fallback
	// helper, which clears the frame/certificate before exposing the graph.
	return verifyNativePlanRetained(ctx, NativePlanVerifierFunc(v.engine.VerifyNativePlan), c, raw, member.run, member.snapshot, member)
}
func TestNativePlanFamilyComparisonIndependentLoadsSharedPreparedVerifier(t *testing.T) {
	source := "jobs: {call: {uses: workflows/child.yml, for-each: {items: [{id: first}, {id: second}], key: '${{ item.id }}'}, with: {payload: '${{ item }}'}}}\n"
	child := "on: {workflow_call: {inputs: {payload: {type: object, required: true}}}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n"
	e, store, engine, boundary, request := envelopeBoundFixture(t, source, child)
	observer := &familyFrameObservedVerifier{engine: engine}
	e.Agents = &familyFrameObservedEngine{envelopeExecutionEngine: engine, observer: observer}
	run, err := e.Run(t.Context(), request)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != 2 {
		t.Fatal(run, err, boundary.calls)
	}
	preflights := engine.preflights.Load()
	observer.mu.Lock()
	observer.groups = nil
	observer.mu.Unlock()
	for range 2 {
		if _, _, err := store.Load(t.Context(), run.ID); err != nil {
			t.Fatal(err)
		}
	}
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if len(observer.groups) != 2 {
		t.Fatalf("prepared groups=%d, want2", len(observer.groups))
	}
	var previous *nativePlanFamilyComparison
	for i, group := range observer.groups {
		if len(group) != 3 {
			t.Fatalf("group%d has%d member comparisons, want3", i, len(group))
		}
		first := group[0]
		if first.frame == nil || !first.empty || first.frame == previous {
			t.Fatalf("group%d did not receive distinct initially empty frame", i)
		}
		seen := map[string]bool{}
		for _, observation := range group {
			if observation.frame != first.frame || seen[observation.id] {
				t.Fatal("frame changed or member repeated within call")
			}
			seen[observation.id] = true
		}
		previous = first.frame
	}
	if boundary.calls != 2 || engine.preflights.Load() != preflights {
		t.Fatal("Load introduced execution/preflight effects")
	}
}
