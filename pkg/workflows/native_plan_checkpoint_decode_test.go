package workflows

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type checkpointDecoderCase struct {
	name             string
	record, snapshot []byte
	generation       int64
	owner            string
}

// These are codec fixtures, not proof of full engine admission. Reuse the
// repeated-definition constructor to exercise real compact tables and controls.
func checkpointDecoderCases(tb testing.TB) []checkpointDecoderCase {
	tb.Helper()
	var cases []checkpointDecoderCase
	for _, shape := range []string{"small", "repeated64", "repeated64_output256KiB"} {
		for _, version := range []int{1, 2} {
			cases = append(cases, checkpointDecoderFixture(tb, version, shape))
		}
	}
	return cases
}

func checkpointDecoderFixture(tb testing.TB, version int, shape string) checkpointDecoderCase {
	tb.Helper()
	snap := compactSnapshotFixture(tb)
	if shape == "small" {
		w := snap.Definitions["workflows/main.yml"]
		job := w.Jobs["review"]
		job.Steps = job.Steps[:1]
		w.Jobs["review"] = job
	}
	origin := strings.Repeat("b", 32)
	snap.NativePlan.Source = &AssetBundle{ID: "source", OriginID: origin}
	snap.NativePlan.Record = &AssetBundle{ID: "record", OriginID: origin}
	snap.Metadata["exact"] = json.Number("9007199254740993")
	run := Run{Version: 1, ID: origin, OriginID: origin, Generation: 7, Owner: "checkpoint-owner", NativePlanSHA: snap.NativePlan.SHA256, Outputs: map[string]any{"exact": json.Number("9007199254740993")}}
	if shape == "repeated64_output256KiB" {
		run.Outputs["result"] = strings.Repeat("x", 256<<10)
	}
	if version == 1 {
		snap.Version = 1
		snap.NativePlan = nil
		run.NativePlanSHA = ""
	}
	record, err := marshalRunRecord(&run)
	if err != nil {
		tb.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		tb.Fatal(err)
	}
	return checkpointDecoderCase{fmt.Sprintf("v%d_%s", version, shape), record, raw, run.Generation, run.Owner}
}

func appendCheckpointField(raw []byte, field string) []byte {
	return append(append(bytes.Clone(raw[:len(raw)-1]), []byte(","+field)...), '}')
}

func compareCheckpointDecoders(t *testing.T, c checkpointDecoderCase, inspect bool) {
	t.Helper()
	compareCheckpointDecoderResults(t, c, inspect)
	comparePublicSnapshotDecoders(t, c.snapshot)
}

func compareCheckpointDecoderResults(t *testing.T, c checkpointDecoderCase, inspect bool) {
	t.Helper()
	oldRun, oldSnap, oldErr := originalCheckpointDecode295(c.record, c.snapshot, c.generation, c.owner, inspect)
	run, snap, err := decodeNativePlanCheckpoint(c.record, c.snapshot, c.generation, c.owner, inspect)
	if !reflect.DeepEqual(oldErr, err) || !reflect.DeepEqual(oldRun, run) || !reflect.DeepEqual(oldSnap, snap) {
		t.Fatalf("checkpoint behavior changed: old error %#v; new error %#v; run equal %v; snapshot equal %v", oldErr, err, reflect.DeepEqual(oldRun, run), reflect.DeepEqual(oldSnap, snap))
	}
}

func comparePublicSnapshotDecoders(t *testing.T, raw []byte) {
	t.Helper()
	// Public Snapshot decoding must also preserve partial values on failures and
	// merge/reset behavior on reused receivers, independently of checkpoint use.
	for _, seed := range []Snapshot{{}, {Version: 91, Metadata: map[string]any{"retained": "value"}}} {
		old := originalSnapshot295(seed)
		current := seed
		if seed.Metadata != nil {
			current.Metadata = map[string]any{"retained": "value"}
		}
		oldErr := decodeJSONWithNumbers(raw, &old)
		err := decodeJSONWithNumbers(raw, &current)
		if !reflect.DeepEqual(oldErr, err) || !reflect.DeepEqual(Snapshot(old), current) {
			t.Fatalf("public snapshot behavior changed: old error %#v; new error %#v", oldErr, err)
		}
	}
}

// Independent top-level parts let the runner schedule the CPU-heavy legacy
// cases in separate race-instrumented processes without sharing mutable state.
func TestCheckpointDecoderDifferentialV1Small(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "small", 0, 1)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part0(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 0, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part1(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 1, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part2(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 2, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part3(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 3, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part4(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 4, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part5(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 5, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part6(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 6, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Part7(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64", 7, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart0(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 0, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart1(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 1, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart2(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 2, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart3(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 3, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart4(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 4, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart5(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 5, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart6(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 6, 8)
}

func TestCheckpointDecoderDifferentialV1Repeated64Output256KiBPart7(t *testing.T) {
	testCheckpointDecoderDifferential(t, 1, "repeated64_output256KiB", 7, 8)
}

func TestCheckpointDecoderDifferentialV2Small(t *testing.T) {
	testCheckpointDecoderDifferential(t, 2, "small", 0, 1)
}

func TestCheckpointDecoderDifferentialV2Repeated64(t *testing.T) {
	testCheckpointDecoderDifferential(t, 2, "repeated64", 0, 1)
}

func TestCheckpointDecoderDifferentialV2Repeated64Output256KiB(t *testing.T) {
	testCheckpointDecoderDifferential(t, 2, "repeated64_output256KiB", 0, 1)
}

func testCheckpointDecoderDifferential(t *testing.T, version int, shape string, part, parts int) {
	t.Helper()
	c := checkpointDecoderFixture(t, version, shape)
	// Outputs belong to the run record. Prove this shape has exactly the same
	// snapshot as repeated64 before leaving its public-only checks to that shape.
	publicSnapshot := shape != "repeated64_output256KiB"
	if !publicSnapshot {
		plain := checkpointDecoderFixture(t, version, "repeated64")
		if !bytes.Equal(c.snapshot, plain.snapshot) {
			t.Fatal("large-output fixture changed the public snapshot input")
		}
	}
	t.Run(c.name, func(t *testing.T) {
		for index, variant := range []string{"valid", "snapshot-unknown", "snapshot-duplicate", "snapshot-escaped-duplicate", "snapshot-case-alias", "snapshot-trailing-space", "snapshot-leading-space", "snapshot-second-value", "snapshot-malformed", "snapshot-null", "snapshot-array", "snapshot-version-string", "snapshot-version-null", "snapshot-version-1-last", "snapshot-version-2-last", "snapshot-null-definitions", "snapshot-unknown-nested", "snapshot-nested-duplicate", "snapshot-deep-128", "snapshot-deep-129", "record-unknown", "record-duplicate", "record-case-alias", "record-owner-null", "record-owner-missing", "record-malformed", "record-second-value", "record-unsupported-version", "generation", "owner", "origin", "disabled", "record-and-snapshot-malformed", "record-strict-and-snapshot-malformed"} {
			if index%parts != part {
				continue
			}
			t.Run(variant, func(t *testing.T) {
				v := c
				inspect := true
				switch variant {
				case "snapshot-unknown":
					v.snapshot = appendCheckpointField(v.snapshot, `"unrecognized":true`)
				case "snapshot-duplicate":
					v.snapshot = appendCheckpointField(v.snapshot, `"version":2`)
				case "snapshot-escaped-duplicate":
					v.snapshot = appendCheckpointField(v.snapshot, `"vers\u0069on":2`)
				case "snapshot-case-alias":
					v.snapshot = bytes.Replace(v.snapshot, []byte(`"version":`), []byte(`"VERSION":`), 1)
				case "snapshot-trailing-space":
					v.snapshot = append(bytes.Clone(v.snapshot), ' ')
				case "snapshot-leading-space":
					v.snapshot = append([]byte(" \n"), v.snapshot...)
				case "snapshot-second-value":
					v.snapshot = append(bytes.Clone(v.snapshot), []byte(` {}`)...)
				case "snapshot-malformed":
					v.snapshot = []byte(`{"version":`)
				case "snapshot-null":
					v.snapshot = []byte(`null`)
				case "snapshot-array":
					v.snapshot = []byte(`[]`)
				case "snapshot-version-string":
					v.snapshot = changeCheckpointJSON(t, v.snapshot, func(m map[string]any) { m["version"] = "2" })
				case "snapshot-version-null":
					v.snapshot = changeCheckpointJSON(t, v.snapshot, func(m map[string]any) { m["version"] = nil })
				case "snapshot-version-1-last":
					v.snapshot = appendCheckpointField(v.snapshot, `"version":1`)
				case "snapshot-version-2-last":
					v.snapshot = appendCheckpointField(v.snapshot, `"version":2`)
				case "snapshot-null-definitions":
					v.snapshot = changeCheckpointJSON(t, v.snapshot, func(m map[string]any) { m["definitions"] = nil })
				case "snapshot-unknown-nested":
					v.snapshot = changeCheckpointJSON(t, v.snapshot, func(m map[string]any) {
						if n, ok := m["native_plan"].(map[string]any); ok {
							n["unrecognized"] = true
						}
					})
				case "snapshot-nested-duplicate":
					v.snapshot = changeCheckpointJSON(t, v.snapshot, func(m map[string]any) { m["metadata"] = json.RawMessage(`{"probe":1,"pr\u006fbe":2}`) })
				case "snapshot-deep-128", "snapshot-deep-129":
					depth := 126
					if variant == "snapshot-deep-129" {
						depth++
					}
					v.snapshot = changeCheckpointJSON(t, v.snapshot, func(m map[string]any) {
						m["metadata"] = json.RawMessage(`{"probe":` + strings.Repeat("[", depth) + `0` + strings.Repeat("]", depth) + `}`)
					})
				case "record-unknown":
					v.record = appendCheckpointField(v.record, `"unrecognized":true`)
				case "record-duplicate":
					v.record = appendCheckpointField(v.record, `"version":1`)
				case "record-case-alias":
					v.record = bytes.Replace(v.record, []byte(`"version":`), []byte(`"VERSION":`), 1)
				case "record-owner-null":
					v.record = bytes.Replace(v.record, []byte(`"native_plan_owner":"checkpoint-owner"`), []byte(`"native_plan_owner":null`), 1)
				case "record-owner-missing":
					v.record = changeCheckpointJSON(t, v.record, func(m map[string]any) { delete(m, "native_plan_owner") })
				case "record-malformed":
					v.record = []byte(`{"version":`)
				case "record-second-value":
					v.record = append(bytes.Clone(v.record), []byte(` {}`)...)
				case "record-unsupported-version":
					v.record = bytes.Replace(v.record, []byte(`"version":1`), []byte(`"version":3`), 1)
				case "generation":
					v.generation++
				case "owner":
					v.owner = "different-owner"
				case "origin":
					v.record = bytes.ReplaceAll(v.record, []byte(strings.Repeat("b", 32)), []byte(strings.Repeat("c", 32)))
				case "disabled":
					inspect = false
				case "record-and-snapshot-malformed":
					v.record = []byte(`{"version":"bad"}`)
					v.snapshot = []byte(`{"version":`)
				case "record-strict-and-snapshot-malformed":
					v.record = appendCheckpointField(v.record, `"unrecognized":true`)
					v.snapshot = []byte(`{"version":`)
				}
				compareCheckpointDecoderResults(t, v, inspect)
				// Record, generation, owner and inspection changes are still checked
				// above. The public decoder sees only snapshot bytes: the valid
				// variant covers unchanged input, with both fresh receiver seeds.
				if publicSnapshot && (variant == "valid" || !bytes.Equal(v.snapshot, c.snapshot)) {
					comparePublicSnapshotDecoders(t, v.snapshot)
				}
				if variant == "snapshot-unknown" || variant == "snapshot-case-alias" || variant == "snapshot-trailing-space" || variant == "record-unknown" || variant == "record-duplicate" || variant == "generation" || variant == "owner" || variant == "disabled" {
					_, _, err := decodeNativePlanCheckpoint(v.record, v.snapshot, v.generation, v.owner, inspect)
					bound := strings.HasPrefix(c.name, "v2_")
					if (err != nil) != bound {
						t.Fatalf("legacy/native acceptance changed: %v", err)
					}
					if bound {
						want := "invalid_retained_native_plan"
						if variant == "disabled" {
							want = "native_plan_execution_disabled"
						}
						if err.Error() != want {
							t.Fatalf("native error changed: %v", err)
						}
					}
				}
				if variant == "valid" {
					run, snap, err := decodeNativePlanCheckpoint(v.record, v.snapshot, v.generation, v.owner, inspect)
					if err != nil || run.Outputs["exact"] != json.Number("9007199254740993") || snap.Metadata["exact"] != json.Number("9007199254740993") {
						t.Fatal("valid precise values rejected or rounded", err)
					}
				}
			})
		}
	})
}

func changeCheckpointJSON(t *testing.T, raw []byte, change func(map[string]any)) []byte {
	t.Helper()
	var value map[string]any
	if err := decodeJSONWithNumbers(raw, &value); err != nil {
		t.Fatal(err)
	}
	change(value)
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCheckpointDecoderPreparedAndCorruptCompactTables(t *testing.T) {
	e, store, engine, boundary, req := boundExecutionFixture(t)
	run, err := e.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if boundary.calls != 0 || engine.nativeCalls.Load() != 0 {
		t.Fatal("fixture preparation executed an effect")
	}
	c := checkpointDecoderCase{name: "prepared", generation: run.Generation, owner: run.Owner}
	if err := store.db.QueryRow("SELECT record,snapshot FROM runs WHERE id=?", run.ID).Scan(&c.record, &c.snapshot); err != nil {
		t.Fatal(err)
	}
	compareCheckpointDecoders(t, c, true)
	// Exercise corrupt references and canonical-table minimality against the old
	// decoder as well as the independently asserted existing snapshot controls.
	c = checkpointDecoderFixture(t, 2, "repeated64")
	for _, variant := range []string{"missing-text", "wrong-text", "missing-agent", "changed-agent-control", "unknown-reference", "unused-text", "null-workflow"} {
		t.Run(variant, func(t *testing.T) {
			v := c
			v.snapshot = changeCheckpointJSON(t, c.snapshot, func(m map[string]any) {
				d := m["definitions"].(map[string]any)
				texts := d["text"].(map[string]any)
				agents := d["agents"].(map[string]any)
				switch variant {
				case "missing-text":
					for k := range texts {
						delete(texts, k)
						break
					}
				case "wrong-text":
					for k := range texts {
						texts[k] = "changed"
						break
					}
				case "missing-agent":
					for k := range agents {
						delete(agents, k)
						break
					}
				case "changed-agent-control":
					for _, a := range agents {
						a.(map[string]any)["model"] = "changed"
						break
					}
				case "unknown-reference":
					dangling := strings.Repeat("0", 64)
					if _, exists := agents[dangling]; exists {
						t.Fatal("dangling-reference fixture unexpectedly has a matching agent")
					}
					for _, w := range d["workflows"].(map[string]any) {
						for _, j := range w.(map[string]any)["jobs"].(map[string]any) {
							step := j.(map[string]any)["steps"].([]any)[0].(map[string]any)
							original, ok := step["agent_definition"].(string)
							if !ok || agents[original] == nil {
								t.Fatal("fixture must replace an existing valid agent reference")
							}
							step["agent_definition"] = dangling
						}
					}
				case "unused-text":
					texts[strings.Repeat("0", 64)] = "unused"
				case "null-workflow":
					for k := range d["workflows"].(map[string]any) {
						d["workflows"].(map[string]any)[k] = nil
						break
					}
				}
			})
			if variant == "unknown-reference" {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(v.snapshot, &fields); err != nil {
					t.Fatal(err)
				}
				var defs nativeSnapshotDefinitions
				if err := nativePlanStrictJSONDepth(fields["definitions"], &defs, 128); err != nil {
					t.Fatal("dangling reference must remain valid strict wire data", err)
				}
				if _, err := defs.hydrate(); err == nil {
					t.Fatal("dangling reference must fail hydration after strict wire decoding")
				}
			}
			compareCheckpointDecoders(t, v, true)
			if _, _, err := decodeNativePlanCheckpoint(v.record, v.snapshot, v.generation, v.owner, true); err == nil {
				t.Fatal("corrupt compact table accepted")
			}
		})
	}
}

// json.Decoder may reuse the UnmarshalJSON callback buffer while checking EOF.
// Verify provenance survives that real outer framing operation, and only binds
// the complete owned input rather than a whitespace-trimmed callback fragment.
func TestCheckpointDecoderProvenanceSurvivesFraming(t *testing.T) {
	c := checkpointDecoderFixture(t, 2, "repeated64")
	for _, whitespace := range []string{"", " ", "\n"} {
		t.Run(fmt.Sprintf("space-%q", whitespace), func(t *testing.T) {
			p := append([]byte(whitespace), c.snapshot...)
			var snap Snapshot
			decoded := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: p}
			if err := decodeJSONWithNumbers(p, &decoded); err != nil {
				t.Fatal(err)
			}
			if got, want := decoded.strict.matches(p), whitespace == ""; got != want {
				t.Fatalf("exact input provenance after framing: got %v, want %v", got, want)
			}
		})
	}
}

// Both decoders consume the same prebuilt bytes in the same process. Report
// timing variability across repetitions; these measurements concern this codec
// only and do not estimate complete workflow execution time.
func BenchmarkCheckpointDecoder(b *testing.B) {
	for _, c := range checkpointDecoderCases(b) {
		b.Run(c.name, func(b *testing.B) {
			for _, decoder := range []struct {
				name   string
				decode func([]byte, []byte, int64, string, bool) (*Run, Snapshot, error)
			}{{"original", originalCheckpointDecode295}, {"current", decodeNativePlanCheckpoint}} {
				b.Run(decoder.name, func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(c.record) + len(c.snapshot)))
					for b.Loop() {
						if _, _, err := decoder.decode(c.record, c.snapshot, c.generation, c.owner, true); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
