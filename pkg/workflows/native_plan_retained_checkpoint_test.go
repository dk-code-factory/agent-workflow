package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func retainedCheckpointFixture(t testing.TB, snap Snapshot) checkpointDecoderCase {
	t.Helper()
	origin := nativeString(snap.Metadata, "origin_run_id")
	binding := *snap.NativePlan
	binding.Source = &AssetBundle{ID: "source", OriginID: origin}
	binding.Record = &AssetBundle{ID: "record", OriginID: origin}
	snap.NativePlan = &binding
	run := Run{Version: 1, ID: origin, OriginID: origin, WorkflowRef: "workflows/main.yml", Generation: 7, Owner: "retained-fixture", NativePlanSHA: snap.NativePlan.SHA256}
	record, err := marshalRunRecord(&run)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	return checkpointDecoderCase{"retained", record, raw, run.Generation, run.Owner}
}

func retainedCheckpointFromCase(t testing.TB, c checkpointDecoderCase) *nativePlanRetainedCheckpoint {
	t.Helper()
	var retained *nativePlanRetainedCheckpoint
	_, _, err := decodeNativePlanCheckpointRetained(c.record, c.snapshot, c.generation, c.owner, true, &retained)
	if err != nil || retained == nil || retained.canonical == nil {
		t.Fatal("missing unexposed checkpoint", err)
	}
	return retained
}

func TestRetainedCheckpoint873DecoderOracle(t *testing.T) {
	for _, version := range []int{1, 2} {
		c := snapshotDispatchFixture(t, version)
		variants := [][]byte{c.snapshot, nil, []byte("null"), []byte("{}"), append(bytes.Clone(c.snapshot), []byte(" true")...), appendCheckpointField(c.snapshot, `"unknown":true`), appendCheckpointField(c.snapshot, `"definitions":{}`)}
		for i, raw := range variants {
			t.Run(fmt.Sprintf("v%d/%d", version, i), func(t *testing.T) {
				for _, inspect := range []bool{false, true} {
					oldRun, oldSnap, oldErr := originalRetainedCheckpoint873(c.record, raw, c.generation, c.owner, inspect)
					retained := &nativePlanRetainedCheckpoint{canonical: &nativeSnapshotDefinitions{}}
					stale := retained
					run, snap, err := decodeNativePlanCheckpointRetained(c.record, raw, c.generation, c.owner, inspect, &retained)
					snapshotDispatchErrors(t, oldErr, err)
					if retained == stale {
						t.Fatal("decode retained a prior observation on success or error")
					}
					if !reflect.DeepEqual(oldRun, run) || !reflect.DeepEqual(oldSnap, snap) {
						t.Fatal("checkpoint/partial state differs")
					}
					if retained != nil && (err != nil || snap.NativePlan == nil) {
						t.Fatal("invalid input received retained provenance")
					}
				}
			})
		}
	}
}

func TestRetainedCheckpoint873NormalizationAndWitnessOracle(t *testing.T) {
	_, _, _, skills := boundSelectedTextSnapshotFixture(t, 2)
	simple := compactSnapshotFixture(t)
	// Exercise all lifecycle lists, nil/empty top-level steps and ordinary
	// implementation removal. The decoder, rather than this test, creates the
	// private eligible graph and canonical tables.
	w := simple.Definitions["workflows/main.yml"]
	leaf := w.Jobs["review"].Steps[0]
	leaf.ContainerImplementation = &ContainerImplementation{ContractVersion: 1, Policy: runtimeexec.Policy{Mode: "local"}}
	parent := Step{ContainerImplementation: leaf.ContainerImplementation, OnResult: []Step{leaf}, OnComplete: []Step{leaf}, OnIncomplete: []Step{leaf}, OnError: []Step{leaf}, OnFailure: []Step{leaf}, Finally: []Step{leaf}, Parallel: []Step{leaf}, Sequence: []Step{leaf}}
	w.Jobs["nested"] = Job{Steps: []Step{parent}, Container: &JobContainer{Image: "fixture", Implementation: leaf.ContainerImplementation}}
	w.Jobs["nil"] = Job{}
	w.Jobs["empty"] = Job{Steps: []Step{}}
	for name, snap := range map[string]Snapshot{"nested": simple, "skills": skills} {
		t.Run(name, func(t *testing.T) {
			member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, snap))
			before, err := json.Marshal(member.snapshot)
			if err != nil {
				t.Fatal(err)
			}
			old, oldErr := originalRetainedNormalization873(t.Context(), member.snapshot.Definitions)
			originalCompact, compactErr := originalRetainedCompact873(t.Context(), member.snapshot.Definitions)
			compact, currentCompactErr := compactNativeDefinitions(t.Context(), member.snapshot.Definitions)
			snapshotDispatchErrors(t, compactErr, currentCompactErr)
			if !reflect.DeepEqual(originalCompact, compact) {
				t.Fatal("ordinary compaction differs from frozen873")
			}
			current, err := normalizeRetainedEnvelopeDefinitions(t.Context(), member.snapshot.Definitions)
			snapshotDispatchErrors(t, oldErr, err)
			if !reflect.DeepEqual(old, current) {
				a, _ := json.Marshal(old)
				b, _ := json.Marshal(current)
				t.Fatalf("normalization differs (bytes equal %v)", bytes.Equal(a, b))
			}
			oldBytes, oldErr := originalRetainedOccurrence873(member.run, member.snapshot)
			currentBytes, err := nativePlanOccurrenceBytesCanonical(member.run, member.snapshot, member.canonical)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(oldBytes, currentBytes) {
				t.Fatal("occurrence serialization differs")
			}
			after, err := json.Marshal(member.snapshot)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("private comparisons mutated snapshot", err)
			}
		})
	}
}

type retainedCancelCounter struct {
	context.Context
	calls, after int
}

func (c *retainedCancelCounter) Err() error {
	c.calls++
	if c.after >= 0 && c.calls > c.after {
		return context.Canceled
	}
	return nil
}

func TestRetainedCheckpoint873CancellationOrder(t *testing.T) {
	member := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
	count := &retainedCancelCounter{Context: context.Background(), after: -1}
	if _, err := originalRetainedNormalization873(count, member.snapshot.Definitions); err != nil {
		t.Fatal(err)
	}
	for fail := 0; fail <= count.calls+1; fail++ {
		oldCtx := &retainedCancelCounter{Context: context.Background(), after: fail}
		ctx := &retainedCancelCounter{Context: context.Background(), after: fail}
		old, oldErr := originalRetainedNormalization873(oldCtx, member.snapshot.Definitions)
		current, err := normalizeRetainedEnvelopeDefinitions(ctx, member.snapshot.Definitions)
		snapshotDispatchErrors(t, oldErr, err)
		if oldCtx.calls != ctx.calls || !reflect.DeepEqual(old, current) {
			t.Fatalf("cancellation order changed after %d calls: %d/%d", fail, oldCtx.calls, ctx.calls)
		}
	}
}

func TestRetainedCheckpointPublicExposureEndsReuse(t *testing.T) {
	member := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
	calls := 0
	custom := NativePlanVerifierFunc(func(_ context.Context, _ *NativePlanCapture, _ json.RawMessage, _ Run, snap Snapshot) error {
		calls++
		if member.canonical != nil {
			t.Fatal("canonical state survived public callback entry")
		}
		snap.Definitions["workflows/main.yml"].Jobs["read"].Steps[0].Definition.Model = "changed"
		return nil
	})
	if err := verifyNativePlanRetained(t.Context(), custom, nil, nil, member.run, member.snapshot, member); err != nil || calls != 1 || member.canonical != nil {
		t.Fatal("public fallback changed", err, calls)
	}
	if member.snapshot.Definitions["workflows/main.yml"].Jobs["read"].Steps[0].Definition.Model != "changed" {
		t.Fatal("public graph observation changed")
	}
}

func TestRetainedCheckpointEngineHeaderOrder(t *testing.T) {
	member := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
	capture := &NativePlanCapture{}
	projection := &NativePlanEnvelopeSnapshotVerifier{capture: capture, origin: member.run.OriginID}
	verifier := projection.BindEngineVerification(member.run.NativePlanSHA, json.RawMessage(`{"engine":1}`), member.snapshot.Roles, member.snapshot.Execution)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, change := range []string{"none", "source", "record", "identity", "binding", "missing", "origin", "roles", "policy"} {
		for _, useContext := range []context.Context{t.Context(), ctx} {
			t.Run(change+fmt.Sprintf("/%v", useContext.Err()), func(t *testing.T) {
				copy := *member
				binding := *copy.snapshot.NativePlan
				copy.snapshot.NativePlan = &binding
				actual, engine := capture, json.RawMessage(`{"engine":1}`)
				switch change {
				case "source":
					actual = nil
				case "record":
					engine = nil
				case "identity":
					copy.run.NativePlanSHA = "changed"
				case "binding":
					copy.snapshot.NativePlan.SHA256 = "changed"
				case "missing":
					copy.snapshot.NativePlan = nil
				case "origin":
					copy.run.OriginID = "changed"
				case "roles":
					copy.snapshot.Roles = json.RawMessage(`{"changed":true}`)
				case "policy":
					copy.snapshot.Execution.Mode = "changed"
				}
				oldErr := originalRetainedEngine873(useContext, actual, capture, engine, json.RawMessage(`{"engine":1}`), copy.run, copy.snapshot, member.run.NativePlanSHA, member.run.OriginID, member.snapshot.Roles, member.snapshot.Execution, projection)
				publicErr := verifier.VerifyNativePlan(useContext, actual, engine, copy.run, copy.snapshot)
				err := verifyNativePlanRetained(useContext, verifier, actual, engine, copy.run, copy.snapshot, &copy)
				snapshotDispatchErrors(t, oldErr, publicErr)
				snapshotDispatchErrors(t, oldErr, err)
				if change != "none" && (err == nil || err.Error() != "invalid_native_plan_verification") {
					t.Fatal("header rejection did not precede cancellation", err)
				}
			})
		}
	}
	// Fresh reads retain independent policy storage, including native tool
	// slices, rather than caching an exposed member's graph.
	other := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
	member.snapshot.Definitions["workflows/main.yml"].Jobs["read"].Steps[0].Definition.NativePolicy.NativeTools[0] = "changed"
	if strings.Join(other.snapshot.Definitions["workflows/main.yml"].Jobs["read"].Steps[0].Definition.NativePolicy.NativeTools, ",") != "Read" {
		t.Fatal("separate checkpoint graphs alias")
	}
}

func TestRetainedCheckpoint873NormalizedBuilderBudgets(t *testing.T) {
	member := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
	base := member.snapshot.Definitions["workflows/main.yml"].Jobs["read"].Steps[0]
	base.ContainerImplementation = &ContainerImplementation{ContractVersion: 1, Policy: runtimeexec.Policy{Mode: "container", Image: strings.Repeat("x", 1<<10)}}
	parent := base
	parent.Parallel, parent.Sequence = []Step{base}, []Step{base}
	parent.OnResult, parent.OnComplete, parent.OnIncomplete = []Step{base}, []Step{base}, []Step{base}
	parent.OnError, parent.OnFailure, parent.Finally = []Step{base}, []Step{base}, []Step{base}
	for _, source := range [][]Step{nil, {}, {base}, {parent}} {
		// This is the baseline's unchanged normalizing mapSteps operation.
		normalized, err := mapSteps(source, "", func(s Step) (Step, error) { s.ContainerImplementation = nil; return s, nil })
		if err != nil {
			t.Fatal(err)
		}
		for _, allowance := range []int64{0, 16, 511, 512, 1024, 4096, 1 << 16} {
			newBuilder := func(normalize bool) nativeSnapshotBuilder {
				return nativeSnapshotBuilder{ctx: t.Context(), remaining: allowance, textIDs: map[string]string{}, agents: map[*AgentDefinition]string{}, data: nativeSnapshotDefinitions{Workflows: map[string]*nativeSnapshotWorkflow{}, Agents: map[string]nativeSnapshotAgent{}, Text: map[string]string{}}, normalize: normalize}
			}
			old, current := newBuilder(false), newBuilder(true)
			oldSteps, oldErr := old.originalRetainedSteps873(normalized, 0)
			currentSteps, err := current.steps(source, 0)
			snapshotDispatchErrors(t, oldErr, err)
			if !reflect.DeepEqual(oldSteps, currentSteps) || old.remaining != current.remaining || old.references != current.references || !reflect.DeepEqual(old.data, current.data) {
				t.Fatalf("normalized builder changed result/resource accounting for %d steps / %d bytes", len(source), allowance)
			}
		}
	}
}

type retainedForbiddenText struct{ calls *int }

func (v retainedForbiddenText) MarshalText() ([]byte, error) {
	*v.calls++
	return []byte("unexpected"), nil
}

func TestRetainedCheckpoint873PublicEncoderRefusals(t *testing.T) {
	for _, text := range []bool{false, true} {
		calls := 0
		var custom any = compactForbiddenMarshaler{calls: &calls}
		if text {
			custom = retainedForbiddenText{calls: &calls}
		}
		member := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
		step := &member.snapshot.Definitions["workflows/main.yml"].Jobs["read"].Steps[0]
		step.With = map[string]any{"custom": custom}
		old, oldErr := originalRetainedNormalization873(t.Context(), member.snapshot.Definitions)
		current, err := normalizeEnvelopeDefinitions(t.Context(), member.snapshot.Definitions)
		snapshotDispatchErrors(t, oldErr, err)
		if !reflect.DeepEqual(old, current) || err == nil || calls != 0 {
			t.Fatal("public normalizer changed pre-encoding refusal", err, calls)
		}
		_, oldErr = originalRetainedOccurrence873(member.run, member.snapshot)
		_, err = nativePlanOccurrenceBytes(member.run, member.snapshot)
		snapshotDispatchErrors(t, oldErr, err)
		if err == nil || calls != 0 {
			t.Fatal("public occurrence changed pre-encoding refusal", err, calls)
		}
	}
}

func TestRetainedCheckpointEngineControlOwnership(t *testing.T) {
	member := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
	capture := &NativePlanCapture{}
	projection := &NativePlanEnvelopeSnapshotVerifier{capture: capture, origin: member.run.OriginID}
	engine, roles := json.RawMessage(`{"engine":1}`), bytes.Clone(member.snapshot.Roles)
	uid, gid := 1000, 1000
	policy := runtimeexec.Policy{Mode: "container", UID: &uid, GID: &gid}
	verifier := projection.BindEngineVerification(member.run.NativePlanSHA, engine, roles, policy).(*nativePlanEnvelopeEngineVerifier)
	engine[0], roles[0] = 'x', 'x'
	if !bytes.Equal(verifier.engine, json.RawMessage(`{"engine":1}`)) || !bytes.Equal(verifier.roles, member.snapshot.Roles) {
		t.Fatal("engine/role encoded controls remain caller mutable")
	}
	// Preserve the old closure's value-copy policy semantics. Actual clirunner
	// rejects network pointers and PinPolicy owns fresh UID/GID integers before
	// calling this constructor; it does not publish those expected pointers.
	if verifier.execution.UID != policy.UID || verifier.execution.GID != policy.GID {
		t.Fatal("policy pointer observation changed")
	}
	uid++
	if *verifier.execution.UID != uid {
		t.Fatal("policy was silently deep-cloned")
	}
}

// Exercise the existing builder's hard depth/reference refusal boundaries
// without allocating a million references or a near-256MiB object. The frozen
// body operates on the old normalized graph, the candidate on the original.
func TestRetainedCheckpoint873BuilderDepthAndReferenceBoundaries(t *testing.T) {
	member := retainedCheckpointFromCase(t, snapshotDispatchFixture(t, 2))
	base := member.snapshot.Definitions["workflows/main.yml"].Jobs["read"].Steps[0]
	base.ContainerImplementation = &ContainerImplementation{ContractVersion: 1}
	for _, depth := range []int{0, 63, 64, 65} {
		source := []Step{base}
		for i := 0; i < depth; i++ {
			source = []Step{{Sequence: source, ContainerImplementation: base.ContainerImplementation}}
		}
		normalized, err := mapSteps(source, "", func(s Step) (Step, error) { s.ContainerImplementation = nil; return s, nil })
		if err != nil {
			t.Fatal(err)
		}
		for _, references := range []int{0, maxNativeSnapshotReferences - 1, maxNativeSnapshotReferences} {
			t.Run(fmt.Sprintf("depth%d/refs%d", depth, references), func(t *testing.T) {
				builder := func(normalize bool) nativeSnapshotBuilder {
					return nativeSnapshotBuilder{ctx: t.Context(), remaining: maxNativeSnapshotBytes, references: references, textIDs: map[string]string{}, agents: map[*AgentDefinition]string{}, data: nativeSnapshotDefinitions{Workflows: map[string]*nativeSnapshotWorkflow{}, Agents: map[string]nativeSnapshotAgent{}, Text: map[string]string{}}, normalize: normalize}
				}
				old, current := builder(false), builder(true)
				oldSteps, oldErr := old.originalRetainedSteps873(normalized, 0)
				currentSteps, err := current.steps(source, 0)
				snapshotDispatchErrors(t, oldErr, err)
				if !reflect.DeepEqual(oldSteps, currentSteps) || old.remaining != current.remaining || old.references != current.references || !reflect.DeepEqual(old.data, current.data) {
					t.Fatal("depth/reference result or accounting changed")
				}
			})
		}
	}
}
