package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// These are independent codec inputs, not captured admission or execution proof.
func snapshotDispatchFixture(tb testing.TB, version int) checkpointDecoderCase {
	tb.Helper()
	origin := strings.Repeat("b", 32)
	policy := &NativeTaskPolicy{Mode: "read-only", Provider: "fixture", Profile: "fixture/v1", NativeTools: []string{"Read"}}
	definition := &AgentDefinition{Name: "reader", Model: "fixture", Bytes: "source text", DeveloperInstructions: "instructions", NativePolicy: policy}
	snap := Snapshot{Version: version, Metadata: map[string]any{"origin_run_id": origin, "exact": json.Number("9007199254740993")}, Roles: json.RawMessage(`{"n":9007199254740993}`), Definitions: map[string]*Workflow{"workflows/main.yml": {Name: "main", Jobs: map[string]Job{"read": {Steps: []Step{{Uses: "agent/run", Definition: definition}}}}}}, Parallel: 4}
	run := Run{Version: 1, ID: origin, OriginID: origin, Generation: 7, Owner: "dispatch-owner", Outputs: map[string]any{"exact": json.Number("9007199254740993")}}
	if version == 2 {
		snap.NativePlan = &NativePlanBinding{Version: 1, SHA256: strings.Repeat("a", 64), Source: &AssetBundle{ID: "source", OriginID: origin}, Record: &AssetBundle{ID: "record", OriginID: origin}}
		run.NativePlanSHA = snap.NativePlan.SHA256
	}
	record, err := marshalRunRecord(&run)
	if err != nil {
		tb.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		tb.Fatal(err)
	}
	return checkpointDecoderCase{fmt.Sprintf("v%d", version), record, raw, run.Generation, run.Owner}
}

func snapshotDispatchSeed(seeded bool) Snapshot {
	if !seeded {
		return Snapshot{}
	}
	return Snapshot{Version: 91, Metadata: map[string]any{"seed": json.Number("17")}, Inputs: map[string]any{"retained": []any{"seed"}}, Roles: json.RawMessage(`{"seed":true}`)}
}

func snapshotDispatchErrors(tb testing.TB, oldErr, err error) {
	tb.Helper()
	if !reflect.DeepEqual(oldErr, err) {
		tb.Fatalf("errors differ: original %#v (%v), candidate %#v (%v)", oldErr, oldErr, err, err)
	}
	for _, target := range []error{io.EOF, io.ErrUnexpectedEOF, context.Canceled, context.DeadlineExceeded, ErrNativePlanExecutionDisabled} {
		if errors.Is(oldErr, target) != errors.Is(err, target) {
			tb.Fatalf("errors.Is changed for %v", target)
		}
	}
	var oldSyntax, syntax *json.SyntaxError
	var oldType, typ *json.UnmarshalTypeError
	var oldMarshal, marshal *json.MarshalerError
	if errors.As(oldErr, &oldSyntax) != errors.As(err, &syntax) || !reflect.DeepEqual(oldSyntax, syntax) || errors.As(oldErr, &oldType) != errors.As(err, &typ) || !reflect.DeepEqual(oldType, typ) || errors.As(oldErr, &oldMarshal) != errors.As(err, &marshal) || !reflect.DeepEqual(oldMarshal, marshal) {
		tb.Fatal("errors.As or concrete fields changed")
	}
}

func compareSnapshotDispatch(tb testing.TB, raw []byte, seeded bool) {
	tb.Helper()
	// Include spare capacity and canaries: neither callback nor Valid may mutate
	// visible input or its backing storage when borrowing the owned bytes.
	storage := make([]byte, len(raw)+17)
	for i := range storage {
		storage[i] = 0x5a
	}
	copy(storage, raw)
	before := bytes.Clone(storage)
	input := storage[:len(raw)]
	originalInput := bytes.Clone(raw)
	oldSnap, snap := snapshotDispatchSeed(seeded), snapshotDispatchSeed(seeded)
	old := originalSnapshotDispatchDecoder8eca{snapshot: &oldSnap, raw: originalInput, strict: &nativeSnapshotStrictWire{raw: []byte("untouched")}}
	current := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: input, strict: &nativeSnapshotStrictWire{raw: []byte("untouched")}}
	oldErr := originalSnapshotDispatchNumbers8eca(originalInput, &old)
	err := current.decode(input)
	snapshotDispatchErrors(tb, oldErr, err)
	if !reflect.DeepEqual(oldSnap, snap) || !reflect.DeepEqual(old.strict, current.strict) || old.strict.matches(originalInput) != current.strict.matches(input) {
		tb.Fatalf("snapshot/partial value/provenance differs for %q (seeded %v)", raw[:min(len(raw), 160)], seeded)
	}
	if !bytes.Equal(storage, before) || !bytes.Equal(originalInput, raw) {
		tb.Fatal("decoder changed input or spare capacity")
	}
}

func compareSnapshotDispatchCheckpoint(tb testing.TB, c checkpointDecoderCase, raw []byte) {
	tb.Helper()
	for _, inspect := range []bool{false, true} {
		oldRun, oldSnap, oldErr := originalSnapshotDispatchCheckpoint8eca(bytes.Clone(c.record), bytes.Clone(raw), c.generation, c.owner, inspect)
		run, snap, err := decodeNativePlanCheckpoint(bytes.Clone(c.record), bytes.Clone(raw), c.generation, c.owner, inspect)
		snapshotDispatchErrors(tb, oldErr, err)
		if !reflect.DeepEqual(oldRun, run) || !reflect.DeepEqual(oldSnap, snap) {
			tb.Fatalf("checkpoint result/partial snapshot differs (inspect %v)", inspect)
		}
	}
}

func TestSnapshotDispatchCorpus(t *testing.T) {
	inputs := []string{"", " ", "\n\r\t", "{}", "[]", "null", "true", "1e1000", `{"version":1}`, `{"version":2}`, `{"version":"bad"}`, `{"version":null}`, `{"version":1e1000}`, `{"version":999999999999999999999999999}`, `{"version":1,"version":2}`, `{"vers\u0069on":1,"version":2}`, `{"VERSION":1}`, `{"version":1,"metadata":{"n":9007199254740993,"e":1e1000,"z":-0,"f":1.00}}`, `{"version":1,"metadata":{"a":1,"a":2}}`, `{"version":1,"metadata":{"s":"\ud800","t":"\udfff","u":"\ud800\udc00"}}`, "{\"version\":1,\"metadata\":{\"s\":\"\xff\"}}", "{\"vers\xffion\":1}", `{"version":1,"metadata":5,"parallel":7}`, `{"version":1,"parallel":"bad","metadata":{"after":true}}`, `{"version":1,"metadata":{"first":true},"parallel":"bad"}`, `{"version":1,"roles":{"raw":1e1000}}`, `{"version":1,}`, `{"version":1,"metadata":{"x":]}}`, `{"version":`, "\xef\xbb\xbf{}", "{\x00}"}
	for i, text := range inputs {
		t.Run(fmt.Sprintf("input-%02d", i), func(t *testing.T) {
			for _, seeded := range []bool{false, true} {
				compareSnapshotDispatch(t, []byte(text), seeded)
			}
			for _, version := range []int{1, 2} {
				compareSnapshotDispatchCheckpoint(t, snapshotDispatchFixture(t, version), []byte(text))
			}
		})
	}
	for _, version := range []int{1, 2} {
		c := snapshotDispatchFixture(t, version)
		variants := [][]byte{c.snapshot, appendCheckpointField(c.snapshot, `"unknown":true`), appendCheckpointField(c.snapshot, `"version":null`), appendCheckpointField(c.snapshot, `"version":1`), appendCheckpointField(c.snapshot, `"vers\u0069on":2`), bytes.Replace(c.snapshot, []byte(`"version":`), []byte(`"VERSION":`), 1)}
		for _, raw := range variants {
			for _, seeded := range []bool{false, true} {
				compareSnapshotDispatch(t, raw, seeded)
			}
			compareSnapshotDispatchCheckpoint(t, c, raw)
		}
	}
}

func TestSnapshotDispatchFramingAndErrorPrecedence(t *testing.T) {
	// Every JSON whitespace, valid extra value and malformed/incomplete suffix.
	// Semantic first-value errors must win before the trailing check on fallback.
	c := snapshotDispatchFixture(t, 2)
	for _, first := range [][]byte{c.snapshot, []byte(`{"version":"bad"}`), []byte(`{"version":1,"parallel":"bad"}`), []byte(`{"version":1,"metadata":{"seen":true}}`)} {
		for _, prefix := range []string{"", " ", "\n", "\r", "\t", " \n\r\t"} {
			for _, suffix := range []string{"", " ", "\n", "\r", "\t", "{}", " {}", " null", " garbage", " {", " \"", " 1e", "\x00", "}"} {
				raw := append(append([]byte(prefix), first...), suffix...)
				compareSnapshotDispatch(t, raw, true)
				compareSnapshotDispatchCheckpoint(t, c, raw)
			}
		}
	}
	for _, suffix := range []string{" {}", " garbage", " {"} {
		var snap Snapshot
		d := nativeCheckpointSnapshotDecoder{snapshot: &snap}
		err := d.decode([]byte(`{"version":"bad"}` + suffix))
		var typed *json.UnmarshalTypeError
		if !errors.As(err, &typed) {
			t.Fatalf("first callback type error lost to trailing input: %v", err)
		}
	}
}

type snapshotDispatchFramingProbe struct {
	calls int
	err   error
}

func (p *snapshotDispatchFramingProbe) UnmarshalJSON([]byte) error { p.calls++; return p.err }

func TestSnapshotDispatchFrozenFramingContract(t *testing.T) {
	sentinel := errors.New("callback first")
	for _, tc := range []struct {
		raw     string
		failure error
		calls   int
		want    error
	}{
		{`{"x":`, nil, 0, io.ErrUnexpectedEOF}, {`{} garbage`, nil, 1, nil}, {`{} garbage`, sentinel, 1, sentinel}, {`{} {`, sentinel, 1, sentinel}, {`{}`, nil, 1, nil},
	} {
		p := snapshotDispatchFramingProbe{err: tc.failure}
		err := originalSnapshotDispatchNumbers8eca([]byte(tc.raw), &p)
		if p.calls != tc.calls || tc.want != nil && !errors.Is(err, tc.want) || tc.raw == `{} garbage` && tc.failure == nil && (err == nil || err.Error() != "expected one JSON value") {
			t.Fatalf("frozen framing assumption failed: %q, calls %d, error %v", tc.raw, p.calls, err)
		}
	}
}

func TestSnapshotDispatchSmallByteCorpus(t *testing.T) {
	// Fixed 32-byte object: all 256 substitutions at each position and every
	// truncation. This bounded small corpus never scans the large inputs per byte.
	base := []byte(`{"version":1,"metadata":{"n":1}}`)
	if len(base) > 64 {
		t.Fatal("small corpus bound changed")
	}
	for end := 0; end <= len(base); end++ {
		compareSnapshotDispatch(t, base[:end], true)
	}
	for i := range base {
		for b := range 256 {
			raw := bytes.Clone(base)
			raw[i] = byte(b)
			compareSnapshotDispatch(t, raw, false)
		}
	}
	t.Logf("%d substitutions, %d truncations", len(base)*256, len(base)+1)
}

func TestSnapshotDispatchDepthAndEligibility(t *testing.T) {
	for _, depth := range []int{127, 128, 129} {
		for _, version := range []int{1, 2} {
			// Root is depth zero; metadata is one and its value starts at two.
			raw := []byte(fmt.Sprintf(`{"version":%d,"metadata":{"deep":`, version) + strings.Repeat("[", depth-2) + "0" + strings.Repeat("]", depth-2) + "}}")
			compareSnapshotDispatch(t, raw, false)
			compareSnapshotDispatchCheckpoint(t, snapshotDispatchFixture(t, version), raw)
		}
	}
	for _, nesting := range []int{10000, 10001} {
		raw := []byte(`{"version":1,"metadata":{"deep":` + strings.Repeat("[", nesting-2) + "0" + strings.Repeat("]", nesting-2) + "}}")
		if json.Valid(raw) != (nesting == 10000) {
			t.Fatal("stdlib nesting fixture changed", nesting)
		}
		compareSnapshotDispatch(t, raw, false)
	}
	const threshold = 1 << 20
	for _, size := range []int{threshold - 1, threshold, threshold + 1} {
		prefix, suffix := `{"version":1,"metadata":{"s":"`, `"}}`
		raw := []byte(prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix)
		if len(raw) != size {
			t.Fatal("size fixture changed")
		}
		compareSnapshotDispatch(t, raw, false)
		// Brace-ending near-end syntax error used to justify bounding Valid's extra
		// failure scan. Above the threshold only the original decoder is invoked.
		raw[len(raw)-2] = ','
		if json.Valid(raw) {
			t.Fatal("malformed eligibility fixture became valid")
		}
		compareSnapshotDispatch(t, raw, true)
	}
}

func TestSnapshotDispatchCorruptTables(t *testing.T) {
	c := snapshotDispatchFixture(t, 2)
	for _, variant := range []string{"missing-text", "wrong-text", "missing-agent", "changed-agent", "unused-text", "null-workflow", "unknown-reference", "inline-definition"} {
		t.Run(variant, func(t *testing.T) {
			raw := changeCheckpointJSON(t, c.snapshot, func(m map[string]any) {
				d := m["definitions"].(map[string]any)
				texts, agents := d["text"].(map[string]any), d["agents"].(map[string]any)
				keys := make([]string, 0, len(texts))
				for key := range texts {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				for key, agent := range agents {
					switch variant {
					case "missing-agent":
						delete(agents, key)
					case "changed-agent":
						agent.(map[string]any)["model"] = "changed"
					}
				}
				switch variant {
				case "missing-text":
					delete(texts, keys[0])
				case "wrong-text":
					texts[keys[0]] = "changed"
				case "unused-text":
					texts[nativeSnapshotID([]byte("unused"))] = "unused"
				}
				for key, workflow := range d["workflows"].(map[string]any) {
					if variant == "null-workflow" {
						d["workflows"].(map[string]any)[key] = nil
						continue
					}
					for _, job := range workflow.(map[string]any)["jobs"].(map[string]any) {
						step := job.(map[string]any)["steps"].([]any)[0].(map[string]any)
						if variant == "unknown-reference" {
							step["agent_definition"] = strings.Repeat("0", 64)
						}
						if variant == "inline-definition" {
							step["agent_definition"] = map[string]any{"model": "inline"}
						}
					}
				}
			})
			compareSnapshotDispatch(t, raw, false)
			compareSnapshotDispatchCheckpoint(t, c, raw)
			var snap Snapshot
			d := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: raw}
			if err := d.decode(raw); err == nil {
				t.Fatal("corrupt compact table accepted")
			}
		})
	}
}

func TestSnapshotDispatchLargeInputs(t *testing.T) {
	inputs := [][]byte{[]byte(`{"version":1,"metadata":{"text":"` + strings.Repeat("x", 171000) + `"}}`)}
	// Optional frozen diagnostic files supply DATA ONLY to codec tests. Ordinary
	// tests have no workspace dependency; configured measurement uses fresh data.
	if dir := os.Getenv("CF_SNAPSHOT_DISPATCH_DATA_DIR"); dir != "" {
		paths, err := filepath.Glob(filepath.Join(dir, "*.snapshot.json"))
		if err != nil || len(paths) < 2 {
			t.Fatal("missing frozen diagnostic data", err)
		}
		sort.Strings(paths)
		for _, path := range paths[:2] {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) > 1<<20 {
				t.Fatal("diagnostic codec-data bound exceeded")
			}
			inputs = append(inputs, raw)
			t.Logf("data-only %s, %d bytes", filepath.Base(path), len(raw))
		}
	}
	for _, raw := range inputs {
		compareSnapshotDispatch(t, raw, false)
		for _, at := range []int{0, len(raw) / 2, len(raw) - 1} {
			for _, replacement := range []byte{0, 0xff} {
				mutated := bytes.Clone(raw)
				mutated[at] = replacement
				compareSnapshotDispatch(t, mutated, false)
			}
			compareSnapshotDispatch(t, raw[:at], false)
		}
		compareSnapshotDispatch(t, append(bytes.Clone(raw), []byte(` {}`)...), false)
	}
}

func TestSnapshotDispatchOwnershipAndConcurrent(t *testing.T) {
	c := snapshotDispatchFixture(t, 2)
	decode := func() Snapshot {
		raw := bytes.Clone(c.snapshot)
		var snap Snapshot
		d := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: raw}
		if err := d.decode(raw); err != nil || !d.strict.matches(raw) {
			t.Fatal("valid snapshot/provenance rejected", err)
		}
		encoded, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		for i := range raw {
			raw[i] = 0xff
		}
		after, err := json.Marshal(snap)
		if err != nil || !bytes.Equal(encoded, after) {
			t.Fatal("returned snapshot aliases input", err)
		}
		return snap
	}
	first, second := decode(), decode()
	first.Metadata["exact"] = "changed"
	first.Roles[0] = ' '
	steps := first.Definitions["workflows/main.yml"].Jobs["read"].Steps
	steps[0].Definition.NativePolicy.NativeTools[0] = "changed"
	peer := second.Definitions["workflows/main.yml"].Jobs["read"].Steps[0]
	if second.Metadata["exact"] != json.Number("9007199254740993") || second.Roles[0] != '{' || peer.Definition.NativePolicy.NativeTools[0] != "Read" {
		t.Fatal("independent decoded graphs aliased")
	}
	type observation struct {
		original, candidate             Snapshot
		originalStrict, candidateStrict *nativeSnapshotStrictWire
		originalErr, candidateErr       error
		originalRaw, candidateRaw       []byte
	}
	observations := make(chan observation, 12*4)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// Cancel queued work and publication if an assertion or the local wait fails.
	// The buffer can hold every result, and is never closed while workers may send.
	for range 12 {
		go func() {
			for range 4 {
				select {
				case <-ctx.Done():
					return
				default:
				}
				originalRaw, candidateRaw := bytes.Clone(c.snapshot), bytes.Clone(c.snapshot)
				original, candidate := snapshotDispatchSeed(true), snapshotDispatchSeed(true)
				old := originalSnapshotDispatchDecoder8eca{snapshot: &original, raw: originalRaw}
				current := nativeCheckpointSnapshotDecoder{snapshot: &candidate, raw: candidateRaw}
				originalErr := originalSnapshotDispatchNumbers8eca(originalRaw, &old)
				candidateErr := current.decode(candidateRaw)
				select {
				case observations <- observation{original, candidate, old.strict, current.strict, originalErr, candidateErr, originalRaw, candidateRaw}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	for received := 0; received < 12*4; received++ {
		var result observation
		select {
		case result = <-observations:
		case <-ctx.Done():
			t.Fatalf("concurrent decode received %d of 48 observations within 30s: %v", received, ctx.Err())
		}
		snapshotDispatchErrors(t, result.originalErr, result.candidateErr)
		if !reflect.DeepEqual(result.original, result.candidate) || !reflect.DeepEqual(result.originalStrict, result.candidateStrict) || !bytes.Equal(result.originalRaw, c.snapshot) || !bytes.Equal(result.candidateRaw, c.snapshot) {
			t.Fatal("concurrent decode changed results, provenance or input")
		}
	}
}

func FuzzSnapshotDispatch8eca(f *testing.F) {
	for _, raw := range []string{`{}`, `{"version":1,"metadata":{"n":1e1000}}`, `{"version":"bad"} {`, `{"version":2,"definitions":null}`, "{\"x\":\"\xff\"}", `{"version":1,}`} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 32<<10 {
			return
		}
		compareSnapshotDispatch(t, raw, true)
	})
}
