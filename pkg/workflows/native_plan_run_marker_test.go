package workflows

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func runMarkerSeed10dd() Run {
	return Run{Version: 7, ID: "seed", Owner: "seed-owner", Generation: 23,
		StartedAt: time.Unix(1234, 0).UTC(),
		Outputs:   map[string]any{"seed": []any{json.Number("9007199254740993"), "preserved"}},
		Jobs:      map[string]JobExecution{"seed": {ID: "seed-job"}}}
}

func compareRunMarkerCarry10dd(t *testing.T, raw []byte) {
	t.Helper()
	before := bytes.Clone(raw)
	old, current, wrapped := runMarkerSeed10dd(), runMarkerSeed10dd(), runMarkerSeed10dd()
	oldErr := originalDecodeRunRecord10dd(raw, &old)
	marker, err := decodeRunRecordWithOwnerMarker(raw, &current)
	wrapperErr := decodeRunRecord(raw, &wrapped)
	if marker != originalRunMarker10dd(raw, "native_plan_owner") || !reflect.DeepEqual(oldErr, err) || !reflect.DeepEqual(oldErr, wrapperErr) || !reflect.DeepEqual(old, current) || !reflect.DeepEqual(old, wrapped) {
		t.Fatalf("run decode differs for %q: marker %v errors old=%#v current=%#v wrapper=%#v; values old=%#v current=%#v wrapper=%#v", raw, marker, oldErr, err, wrapperErr, old, current, wrapped)
	}
	if !bytes.Equal(before, raw) {
		t.Fatal("run input mutated")
	}
}

func compareMarkerCheckpoint10dd(t *testing.T, c checkpointDecoderCase, inspect bool) {
	t.Helper()
	recordBefore, snapshotBefore := bytes.Clone(c.record), bytes.Clone(c.snapshot)
	oldRun, oldSnap, oldErr := originalCheckpointDecode10dd(c.record, c.snapshot, c.generation, c.owner, inspect)
	run, snap, err := decodeNativePlanCheckpoint(c.record, c.snapshot, c.generation, c.owner, inspect)
	if !reflect.DeepEqual(oldErr, err) || !reflect.DeepEqual(oldRun, run) || !reflect.DeepEqual(oldSnap, snap) {
		t.Fatalf("checkpoint changed: old error %#v current %#v; runs equal %v snapshots equal %v", oldErr, err, reflect.DeepEqual(oldRun, run), reflect.DeepEqual(oldSnap, snap))
	}
	if !bytes.Equal(recordBefore, c.record) || !bytes.Equal(snapshotBefore, c.snapshot) {
		t.Fatal("checkpoint input mutated")
	}
}

func TestRunMarkerCarryInitialDecode10dd(t *testing.T) {
	corpus := markerPresenceCorpus()
	for _, text := range []string{
		`{"id":"changed","version":"wrong"}`,
		`{"native_plan_owner":"new","id":"changed","version":"wrong"}`,
		`{"native_plan_owner":"new","outputs":{"seed":{"changed":true}},"version":"wrong"}`,
		`{"outputs":{"seed":{"changed":true}},"version":"wrong"}`,
		`{"native_plan_owner":null,"outputs":{"exact":9007199254740993,"large":1e9999,"zero":-0}}`,
		`{"NATIVE_PLAN_OWNER":"upper","native_plan_owner":"last"}`,
		`{"native_plan_own\u0065r":"escaped","outputs":{"x":1}}`,
		`{"native_plan_owner":false,"id":"changed"}`,
		`{"outputs":[],"id":"changed"}`,
		`{"native_plan_owner":"new","outputs":[],"id":"changed"}`,
		`{"started_at":"not-a-time","native_plan_owner":"new"}`,
		`{"unknown":{"native_plan_owner":"nested"},"outputs":{"unknown":{"nested":true}}}`,
	} {
		corpus = append(corpus, []byte(text))
	}
	for i, raw := range corpus {
		t.Run(fmt.Sprint(i), func(t *testing.T) { compareRunMarkerCarry10dd(t, raw) })
	}
	base := []byte(`{"native_plan_owner":"owner","version":1,"outputs":{"n":9007199254740993}}`)
	for i := range base {
		compareRunMarkerCarry10dd(t, base[:i])
		for value := range 256 {
			raw := bytes.Clone(base)
			raw[i] = byte(value)
			compareRunMarkerCarry10dd(t, raw)
		}
	}
}

func TestRunMarkerCarryCheckpoint10dd(t *testing.T) {
	for _, c := range checkpointDecoderCases(t) {
		t.Run(c.name, func(t *testing.T) {
			for _, variant := range []string{"valid", "owner-missing", "owner-null", "owner-case", "owner-escaped", "owner-duplicate", "owner-wrong-type", "sha-only", "record-unknown", "snapshot-malformed", "strict-record-and-snapshot-malformed", "record-and-snapshot-malformed", "snapshot-marker-only", "record-trailing", "record-malformed-after-marker", "snapshot-unknown", "generation", "owner", "disabled"} {
				t.Run(variant, func(t *testing.T) {
					v := c
					inspect := true
					switch variant {
					case "owner-missing", "sha-only":
						v.record = changeCheckpointJSON(t, c.record, func(m map[string]any) {
							delete(m, "native_plan_owner")
							if variant == "sha-only" {
								m["native_plan_sha"] = "present"
							}
						})
					case "owner-null":
						v.record = appendCheckpointField(c.record, `"native_plan_owner":null`)
					case "owner-case":
						v.record = bytes.ReplaceAll(c.record, []byte(`"native_plan_owner"`), []byte(`"NATIVE_PLAN_OWNER"`))
					case "owner-escaped":
						v.record = bytes.ReplaceAll(c.record, []byte(`"native_plan_owner"`), []byte(`"native_plan_own\u0065r"`))
					case "owner-duplicate":
						v.record = appendCheckpointField(c.record, `"native_plan_owner":"other"`)
					case "owner-wrong-type":
						v.record = appendCheckpointField(c.record, `"native_plan_owner":{}`)
					case "record-unknown":
						v.record = appendCheckpointField(c.record, `"unrecognized":true`)
					case "snapshot-malformed":
						v.snapshot = []byte(`{"version":`)
					case "strict-record-and-snapshot-malformed":
						v.record = appendCheckpointField(c.record, `"unrecognized":true`)
						v.snapshot = []byte(`{"version":`)
					case "record-and-snapshot-malformed":
						v.record = []byte(`{"id":"partial","version":"wrong"}`)
						v.snapshot = []byte(`{"version":`)
					case "snapshot-marker-only":
						v.record = []byte(`{"version":1,"id":"legacy"}`)
						v.snapshot = appendCheckpointField(c.snapshot, `"native_plan":null`)
					case "record-trailing":
						v.record = append(bytes.Clone(c.record), []byte(` {}`)...)
					case "record-malformed-after-marker":
						v.record = append(bytes.Clone(c.record[:len(c.record)-1]), []byte(`,"broken":}`)...)
					case "snapshot-unknown":
						v.snapshot = appendCheckpointField(c.snapshot, `"unrecognized":true`)
					case "generation":
						v.generation++
					case "owner":
						v.owner = "different-owner"
					case "disabled":
						inspect = false
					}
					compareMarkerCheckpoint10dd(t, v, inspect)
				})
			}
		})
	}
}

func TestRunMarkerCarryFreshInvocation10dd(t *testing.T) {
	raw := []byte(`{"version":1,"native_plan_owner":"owner"}`)
	var first, second Run
	if marker, err := decodeRunRecordWithOwnerMarker(raw, &first); err != nil || !marker {
		t.Fatal("initial marker", marker, err)
	}
	copy(raw, bytes.Replace(raw, []byte("native_plan_owner"), []byte("native_plan_other"), 1))
	if marker, err := decodeRunRecordWithOwnerMarker(raw, &second); err != nil || marker {
		t.Fatal("marker escaped invocation", marker, err)
	}
}

func FuzzRunMarkerCarry10dd(f *testing.F) {
	for _, raw := range [][]byte{[]byte(`null`), []byte(`{"version":1,"id":"legacy"}`), []byte(`{"native_plan_owner":"owner","outputs":{"n":9007199254740993}}`), []byte(`{"native_plan_owner":null,"version":"bad"}`)} {
		f.Add(raw, []byte(`{"version":1,"definitions":null}`), true)
	}
	f.Fuzz(func(t *testing.T, record, snapshot []byte, inspect bool) {
		compareRunMarkerCarry10dd(t, record)
		compareMarkerCheckpoint10dd(t, checkpointDecoderCase{record: record, snapshot: snapshot, generation: 23, owner: "seed-owner"}, inspect)
	})
}

func BenchmarkRunMarkerCarryCheckpoint10dd(b *testing.B) {
	cases := checkpointDecoderCases(b)
	if directory := os.Getenv("AGENT_WORKFLOW_CHECKPOINT_CAPTURE"); directory != "" {
		raw, err := os.ReadFile(filepath.Join(directory, "manifest.json"))
		if err != nil {
			b.Fatal(err)
		}
		var manifest struct {
			Samples []struct {
				Name       string
				Generation int64
				Owner      string
				Record     struct{ Path string }
				Snapshot   struct{ Path string }
			}
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			b.Fatal(err)
		}
		for _, sample := range manifest.Samples {
			record, err := os.ReadFile(sample.Record.Path)
			if err != nil {
				b.Fatal(err)
			}
			snapshot, err := os.ReadFile(sample.Snapshot.Path)
			if err != nil {
				b.Fatal(err)
			}
			cases = append(cases, checkpointDecoderCase{name: "retained_" + sample.Name, record: record, snapshot: snapshot, generation: sample.Generation, owner: sample.Owner})
		}
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.Logf("record-bytes=%d record-sha256=%x snapshot-bytes=%d snapshot-sha256=%x", len(c.record), sha256.Sum256(c.record), len(c.snapshot), sha256.Sum256(c.snapshot))
			for _, fn := range []struct {
				name   string
				decode func([]byte, []byte, int64, string, bool) (*Run, Snapshot, error)
			}{{"original", originalCheckpointDecode10dd}, {"current", decodeNativePlanCheckpoint}} {
				b.Run(fn.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						if _, _, err := fn.decode(c.record, c.snapshot, c.generation, c.owner, true); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

func TestRunMarkerCarryDepth10dd(t *testing.T) {
	for _, depth := range []int{63, 64, 65, 127, 128, 129} {
		raw := []byte(`{"native_plan_owner":"owner","outputs":{"nested":` + strings.Repeat("[", depth) + `9007199254740993` + strings.Repeat("]", depth) + `}}`)
		compareRunMarkerCarry10dd(t, raw)
		compareMarkerCheckpoint10dd(t, checkpointDecoderCase{record: raw, snapshot: []byte(`{"version":1}`)}, true)
	}
}
