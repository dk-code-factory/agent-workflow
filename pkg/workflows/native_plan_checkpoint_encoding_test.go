package workflows

import (
	"bytes"
	"encoding"
	"encoding/json"
	"reflect"
	"testing"
)

type checkpointJSONEncoderTrap struct{ calls *int }

func (v checkpointJSONEncoderTrap) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte(`"custom-json-encoder-ran"`), nil
}

type checkpointTextEncoderTrap struct{ calls *int }

func (v checkpointTextEncoderTrap) MarshalText() ([]byte, error) {
	*v.calls++
	return []byte("custom-text-encoder-ran"), nil
}

var _ json.Marshaler = checkpointJSONEncoderTrap{}
var _ encoding.TextMarshaler = checkpointTextEncoderTrap{}

// Go encoder values cannot arrive in JSON decoder input. This checks the
// adjacent snapshot encoding boundary independently, using the frozen original
// MarshalJSON implementation rather than delegating the oracle to current code.
func TestCheckpointSnapshotEncodingBoundaryCompatibility(t *testing.T) {
	placements := []struct {
		name string
		put  func(*Snapshot, any)
	}{
		{"metadata", func(s *Snapshot, value any) { s.Metadata["probe"] = value }},
		{"definition-step-with", func(s *Snapshot, value any) {
			w := s.Definitions["workflows/main.yml"]
			job := w.Jobs["review"]
			job.Steps[0].With = map[string]any{"probe": value}
			w.Jobs["review"] = job
		}},
		{"definition-schema", func(s *Snapshot, value any) {
			s.Definitions["workflows/main.yml"].Schemas = map[string]map[string]any{"probe": {"default": value}}
		}},
	}
	encoders := []struct {
		name  string
		value func(*int) any
	}{
		{"valid-json-data", func(*int) any {
			return map[string]any{"exact": json.Number("9007199254740993"), "nested": []any{"ordinary", true, nil}}
		}},
		{"json-marshaler", func(calls *int) any { return checkpointJSONEncoderTrap{calls: calls} }},
		{"json-marshaler-pointer", func(calls *int) any { return &checkpointJSONEncoderTrap{calls: calls} }},
		{"text-marshaler", func(calls *int) any { return checkpointTextEncoderTrap{calls: calls} }},
		{"text-marshaler-pointer", func(calls *int) any { return &checkpointTextEncoderTrap{calls: calls} }},
	}
	for _, placement := range placements {
		for _, encoder := range encoders {
			t.Run(placement.name+"/"+encoder.name, func(t *testing.T) {
				// Separate snapshots and counters detect either implementation invoking an
				// encoder, without letting shared mutable state hide a compatibility error.
				oldCalls, calls := 0, 0
				oldSnapshot, snapshot := compactSnapshotFixture(t), compactSnapshotFixture(t)
				placement.put(&oldSnapshot, encoder.value(&oldCalls))
				placement.put(&snapshot, encoder.value(&calls))
				oldRaw, oldErr := originalSnapshot295(oldSnapshot).MarshalJSON()
				raw, err := snapshot.MarshalJSON()
				if !reflect.DeepEqual(oldErr, err) || reflect.TypeOf(oldErr) != reflect.TypeOf(err) || !bytes.Equal(oldRaw, raw) {
					t.Fatalf("encoding boundary changed: old error %#v (%T), current error %#v (%T), bytes equal %v", oldErr, oldErr, err, err, bytes.Equal(oldRaw, raw))
				}
				if oldCalls != 0 || calls != 0 {
					t.Fatalf("forbidden custom encoder invoked: original %d, current %d", oldCalls, calls)
				}
				if encoder.name == "valid-json-data" {
					if err != nil || len(raw) == 0 {
						t.Fatal("valid neighboring JSON data failed encoding", err)
					}
					var oldDecoded originalSnapshot295
					var decoded Snapshot
					if err := decodeJSONWithNumbers(oldRaw, &oldDecoded); err != nil {
						t.Fatal(err)
					}
					if err := decodeJSONWithNumbers(raw, &decoded); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(Snapshot(oldDecoded), decoded) || !reflect.DeepEqual(snapshot, decoded) {
						t.Fatal("valid neighboring JSON data or precise numbers changed")
					}
				} else {
					if raw != nil || oldRaw != nil || err == nil || err.Error() != "native_plan_storage_materialization_limit" || oldErr.Error() != err.Error() {
						t.Fatalf("forbidden encoder error or result changed: old bytes %v error %v; current bytes %v error %v", oldRaw, oldErr, raw, err)
					}
				}
			})
		}
	}
}
