package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

func compactSnapshotFixture(t testing.TB) Snapshot {
	t.Helper()
	text := strings.Repeat("definition text ", 4096)
	definition := &AgentDefinition{Name: "review", Description: "Read", Source: "workflows/review.yaml", Bytes: text, DeveloperInstructions: text, Model: "first", NativePolicy: &NativeTaskPolicy{Mode: "read-only", Provider: "fixture", Profile: "fixture/v1", NativeTools: []string{"Read"}}}
	steps := make([]Step, 64)
	for i := range steps {
		copy := *definition
		copy.NativePolicy = cloneNativeSnapshotPolicy(definition.NativePolicy)
		steps[i] = Step{Uses: "agent/run", Definition: &copy, Definitions: map[string]*AgentDefinition{"a": &copy}}
	}
	second := *definition
	second.Model = "second"
	second.Source = "workflows/other.yaml"
	second.NativePolicy = cloneNativeSnapshotPolicy(definition.NativePolicy)
	second.NativePolicy.NativeTools = []string{"Glob"}
	steps[1].Definition = &second
	all := map[string]*Workflow{"workflows/main.yml": {Jobs: map[string]Job{"review": {Steps: steps}}}}
	snap, err := snapshotFor(all, RunRequest{nativePlanBinding: &NativePlanBinding{Version: 1, SHA256: strings.Repeat("a", 64)}, Metadata: map[string]any{"origin_run_id": strings.Repeat("b", 32)}}, json.RawMessage(`{"fixture":true}`), 4)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestNativeBoundSnapshotRepeatedDefinitionsRemainCompact(t *testing.T) {
	snap := compactSnapshotFixture(t)
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	definition := snap.Definitions["workflows/main.yml"].Jobs["review"].Steps[0].Definition
	if len(raw) > len(definition.Bytes)*4 {
		t.Fatal("repeated text expanded", len(raw), len(definition.Bytes))
	}
	var restored Snapshot
	if err = decodeJSONWithNumbers(raw, &restored); err != nil {
		t.Fatal(err)
	}
	steps := restored.Definitions["workflows/main.yml"].Jobs["review"].Steps
	if !reflect.DeepEqual(restored, snap) {
		t.Fatal("complete admitted controls changed")
	}
	if steps[0].Definition == steps[2].Definition || steps[0].Definition.NativePolicy == steps[2].Definition.NativePolicy {
		t.Fatal("mutable controls shared")
	}
	if unsafe.StringData(steps[0].Definition.Bytes) != unsafe.StringData(steps[2].Definition.Bytes) || unsafe.StringData(steps[0].Definition.Bytes) != unsafe.StringData(steps[0].Definition.DeveloperInstructions) {
		t.Fatal("immutable common text copied")
	}
	steps[0].Definition.NativePolicy.NativeTools[0] = "changed"
	if steps[2].Definition.NativePolicy.NativeTools[0] != "Read" || steps[1].Definition.Model != "second" || steps[1].Definition.Source != "workflows/other.yaml" || steps[1].Definition.NativePolicy.NativeTools[0] != "Glob" {
		t.Fatal("occurrence controls aliased")
	}
	again, err := json.Marshal(snap)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatal("source snapshot mutated", err)
	}
}

func TestNativeBoundSnapshotRejectsTableAndReferenceCorruption(t *testing.T) {
	for _, variant := range []string{"missing-text", "wrong-text", "missing-agent", "changed-model", "changed-policy", "unknown-reference", "unused-agent", "unused-text"} {
		t.Run(variant, func(t *testing.T) {
			snap := compactSnapshotFixture(t)
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			job := defs.Workflows["workflows/main.yml"].Jobs["review"]
			id := job.Steps[0].Definition
			a := defs.Agents[id]
			switch variant {
			case "missing-text":
				delete(defs.Text, a.Bytes)
			case "wrong-text":
				defs.Text[a.Bytes] = "wrong"
			case "missing-agent":
				delete(defs.Agents, id)
			case "changed-model":
				a.Model = a.Source
				defs.Agents[id] = a
			case "changed-policy":
				a.NativePolicy.NativeTools[0] = "changed"
				defs.Agents[id] = a
			case "unknown-reference":
				job.Steps[0].Definition = strings.Repeat("0", 64)
				defs.Workflows["workflows/main.yml"].Jobs["review"] = job
			case "unused-agent":
				a.Model = a.Source
				b, _ := json.Marshal(a)
				defs.Agents[nativeSnapshotID(b)] = a
			case "unused-text":
				defs.Text[nativeSnapshotID([]byte("unused"))] = "unused"
			}
			if _, err = defs.hydrate(); err == nil {
				t.Fatal("corrupt table accepted")
			}
		})
	}
}

func TestNativeBoundSnapshotFingerprintAndRedactionUseCompactValues(t *testing.T) {
	snap := compactSnapshotFixture(t)
	before, err := admittedBoundFingerprint(snap.Definitions, snap.Roles, runtimeexec.Policy{}, nil)
	if err != nil || before == "" {
		t.Fatal(err)
	}
	recorder := &compactAdmissionRecorder{}
	if err = (redactedStore{Journal: recorder, secrets: map[string]string{"unused": "absent credential"}}).Admit(t.Context(), &Run{}, snap); err != nil || recorder.admissions != 1 {
		t.Fatal("nonsecret compact admission refused", err)
	}
	text := snap.Definitions["workflows/main.yml"].Jobs["review"].Steps[0].Definition.Bytes
	if err = (redactedStore{Journal: recorder, secrets: map[string]string{"literal": text}}).Admit(t.Context(), &Run{}, snap); err == nil || recorder.admissions != 1 {
		t.Fatal("credential text entered intern table")
	}
	snap.Definitions["workflows/main.yml"].Jobs["review"].Steps[0].Definition.Model = "different"
	after, err := admittedBoundFingerprint(snap.Definitions, snap.Roles, runtimeexec.Policy{}, nil)
	if err != nil || before == after {
		t.Fatal("admitted model omitted from fingerprint", err)
	}
}

type compactAdmissionRecorder struct {
	Journal
	admissions int
}

func (r *compactAdmissionRecorder) Admit(context.Context, *Run, Snapshot) error {
	r.admissions++
	return nil
}

func TestNativeSnapshotLegacyEncodingAndHashStayUnchanged(t *testing.T) {
	snap := compactSnapshotFixture(t)
	snap.Version = 1
	snap.NativePlan = nil
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(snapshotJSON(snap))
	if err != nil || !bytes.Equal(raw, legacy) {
		t.Fatal("legacy serialization changed", err)
	}
	var restored Snapshot
	if err = decodeJSONWithNumbers(raw, &restored); err != nil || !reflect.DeepEqual(snap, restored) {
		t.Fatal("legacy hydrated values changed", err)
	}
	all := snap.Definitions
	ordinary, err := snapshotFor(all, RunRequest{}, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	for ref, w := range all {
		if ordinary.Hashes[ref] != actionHash(w) {
			t.Fatal("legacy hash changed")
		}
	}
}

func TestNativeSnapshotPreflightIsBoundedAndCancelledBeforeEncoding(t *testing.T) {
	snap := compactSnapshotFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := compactNativeDefinitions(ctx, snap.Definitions); err == nil {
		t.Fatal("cancelled compact materialization accepted")
	}
	remaining := int64(64)
	if nativeSnapshotWeight(reflect.ValueOf(strings.Repeat("x", 64)), &remaining, 0) {
		t.Fatal("encoded-size preflight did not reject before marshal")
	}
	builder := nativeSnapshotBuilder{ctx: t.Context(), remaining: 16, textIDs: map[string]string{}, data: nativeSnapshotDefinitions{Text: map[string]string{}}}
	if _, err := builder.text("content"); err == nil || len(builder.data.Text) != 0 {
		t.Fatal("text allocated before allowance")
	}
}

type compactForbiddenMarshaler struct{ calls *int }

func (v compactForbiddenMarshaler) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte(`"unexpected"`), nil
}
func TestNativeSnapshotRejectsCustomEncodingBeforeCallingIt(t *testing.T) {
	calls := 0
	snap := compactSnapshotFixture(t)
	if snap.Version != nativePlanSnapshotVersion || snap.NativePlan == nil {
		t.Fatal("custom encoding guard fixture must use the bound snapshot path")
	}
	snap.Metadata["custom"] = compactForbiddenMarshaler{calls: &calls}
	if _, err := json.Marshal(snap); err == nil || calls != 0 {
		t.Fatal("custom encoder escaped preflight", err, calls)
	}
}

func TestNativeSnapshotHydrationChargesRepeatedPolicyCopies(t *testing.T) {
	// Exercise the production debit with a small budget and disposable in-memory
	// data instead of allocating the multi-gigabyte malicious snapshot.
	definition := &AgentDefinition{Name: "review", NativePolicy: &NativeTaskPolicy{Mode: "read-only", NativeTools: make([]string, 1024)}}
	for i := range definition.NativePolicy.NativeTools {
		definition.NativePolicy.NativeTools[i] = "Read"
	}
	steps := make([]Step, 1024)
	for i := range steps {
		steps[i] = Step{Uses: "agent/run", Definition: definition}
	}
	defs, err := compactNativeDefinitions(t.Context(), map[string]*Workflow{"main.yml": {Jobs: map[string]Job{"review": {Steps: steps}}}})
	if err != nil {
		t.Fatal(err)
	}
	allowance := int64(maxNativeSnapshotBytes)
	if !nativeSnapshotWeight(reflect.ValueOf(defs), &allowance, 0) {
		t.Fatal("compact graph exceeds fixture budget")
	}
	compactCost := int64(maxNativeSnapshotBytes) - allowance
	_, err = defs.hydrateCanonicalWithin(compactCost + (1 << 20))
	if err == nil || err.Error() != "native_plan_storage_materialization_limit" {
		t.Fatal("repeated mutable policy allocation escaped hydration budget", err)
	}
	// A modest valid family still detaches each mutable policy and tool slice.
	job := defs.Workflows["main.yml"].Jobs["review"]
	job.Steps = job.Steps[:2]
	defs.Workflows["main.yml"].Jobs["review"] = job
	hydrated, err := defs.hydrateCanonicalWithin(compactCost + (1 << 20))
	if err != nil {
		t.Fatal(err)
	}
	restored := hydrated.workflows["main.yml"].Jobs["review"].Steps
	restored[0].Definition.NativePolicy.NativeTools[0] = "changed"
	if restored[1].Definition.NativePolicy.NativeTools[0] != "Read" || definition.NativePolicy.NativeTools[0] != "Read" {
		t.Fatal("bounded hydration shared mutable policy state")
	}
}

func TestNativeSnapshotHydrationChargesRepeatedHighEffortDefinitions(t *testing.T) {
	worker, _ := highEffortFixture()
	definition := worker.Definition
	steps := make([]Step, 1024)
	for i := range steps {
		steps[i] = Step{Uses: "agent/run", Definition: definition}
	}
	defs, err := compactNativeDefinitions(t.Context(), map[string]*Workflow{"main.yml": {Jobs: map[string]Job{"review": {Steps: steps}}}})
	if err != nil {
		t.Fatal(err)
	}
	allowance := int64(maxNativeSnapshotBytes)
	if !nativeSnapshotWeight(reflect.ValueOf(defs), &allowance, 0) {
		t.Fatal("compact fixture exceeds budget")
	}
	compactCost := int64(maxNativeSnapshotBytes) - allowance
	if _, err := defs.hydrateCanonicalWithin(compactCost + (16 << 10)); err == nil || err.Error() != "native_plan_storage_materialization_limit" {
		t.Fatal("high effort definitions bypassed per-occurrence allocation debit", err)
	}
	job := defs.Workflows["main.yml"].Jobs["review"]
	job.Steps = job.Steps[:2]
	defs.Workflows["main.yml"].Jobs["review"] = job
	hydrated, err := defs.hydrateCanonicalWithin(compactCost + (16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	restored := hydrated.workflows["main.yml"].Jobs["review"].Steps
	for _, step := range restored {
		if !reflect.DeepEqual(step.Definition, definition) {
			t.Fatal("hydration changed high effort controls", step.Definition)
		}
	}
	restored[0].Definition.NativeEffortProfile = "changed"
	if restored[1].Definition.NativeEffortProfile != ClaudeNativeHighProfile || definition.NativeEffortProfile != ClaudeNativeHighProfile {
		t.Fatal("high effort definitions share mutable state")
	}
}
