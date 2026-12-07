package workflows

import (
	"bytes"
	"encoding/json"
	"reflect"
)

// A debit belongs only to this freshly decoded, unexposed canonical pointer.
// It is not a validation result for other values, other depths or later reads.
type nativeSnapshotWeightDebit struct {
	definitions *nativeSnapshotDefinitions
	debit       int64
}

func (d *nativeSnapshotWeightDebit) consume(defs *nativeSnapshotDefinitions, remaining *int64) bool {
	if d != nil && d.definitions == defs && d.debit > 0 && *remaining >= d.debit {
		*remaining -= d.debit
		return true
	}
	before := *remaining
	if !nativeSnapshotWeight(reflect.ValueOf(defs), remaining, 0) {
		return false
	}
	if d != nil {
		*d = nativeSnapshotWeightDebit{definitions: defs, debit: before - *remaining}
	}
	return true
}

// This state is allocated by the family reader, not by a prepared verifier.
// Only owned encoded bytes and an unexposed pure JSON parse survive comparisons;
// each independent family call starts empty even if its verifier is shared.
type nativePlanFamilyComparison struct {
	left       []byte
	parsed     any
	projection *NativePlanEnvelopeSnapshotVerifier
}

const (
	maxNativePlanComparisonBytes   = 1 << 20
	maxNativePlanComparisonEntries = 16384
)

func (c *nativePlanFamilyComparison) clear() {
	if c != nil {
		c.left, c.parsed, c.projection = nil, nil, nil
	}
}

func (c *nativePlanFamilyComparison) equal(left, right any) bool {
	if c == nil {
		return JSONValuesEqual(left, right)
	}
	// Preserve Marshal(left), decode(left), Marshal(right), decode(right).
	// A fresh Marshal observes mutable aliases and every custom callback.
	raw, err := json.Marshal(left)
	if err != nil {
		c.clear()
		return false
	}
	var a any
	if len(raw) <= maxNativePlanComparisonBytes && bytes.Equal(raw, c.left) {
		a = c.parsed
	} else {
		c.clear()
		if err := decodeJSONWithNumbers(raw, &a); err != nil {
			return false
		}
		if len(raw) <= maxNativePlanComparisonBytes {
			remaining := maxNativePlanComparisonEntries
			if nativePlanComparisonBound(a, &remaining, 0) {
				// json.Marshal returned owned output, never a callback's buffer.
				c.left, c.parsed = raw, a
			}
		}
	}
	raw, err = json.Marshal(right)
	if err != nil {
		return false
	}
	var b any
	if err := decodeJSONWithNumbers(raw, &b); err != nil {
		return false
	}
	return normalizedSchemaValuesEqual(a, b)
}

// Only the retained reader calls this with its private source projection and
// an unexposed checkpoint. Generic comparisons still observe every Marshal.
func (c *nativePlanFamilyComparison) equalProjection(projection *NativePlanEnvelopeSnapshotVerifier, right any) bool {
	if c == nil {
		return JSONValuesEqual(projection.definitions, right)
	}
	if c.projection != projection || c.left == nil {
		equal := c.equal(projection.definitions, right)
		if c.left != nil {
			c.projection = projection
		}
		return equal
	}
	// Only the left immutable source graph is shared. Every member still
	// serializes and semantically decodes its independently normalized graph.
	raw, err := json.Marshal(right)
	if err != nil {
		return false
	}
	var actual any
	if decodeJSONWithNumbers(raw, &actual) != nil {
		return false
	}
	return normalizedSchemaValuesEqual(c.parsed, actual)
}

// Bound retained map/array overhead as well as encoded bytes. The input is the
// standard decoder's pure JSON value; no schema or custom type is interpreted.
func nativePlanComparisonBound(value any, remaining *int, depth int) bool {
	if depth > 128 || *remaining <= 0 {
		return false
	}
	*remaining--
	switch value := value.(type) {
	case map[string]any:
		for _, child := range value {
			// Object keys also consume retained storage.
			if *remaining <= 0 {
				return false
			}
			*remaining--
			if !nativePlanComparisonBound(child, remaining, depth+1) {
				return false
			}
		}
	case []any:
		for _, child := range value {
			if !nativePlanComparisonBound(child, remaining, depth+1) {
				return false
			}
		}
	}
	return true
}

// Only hydrateCanonical can capture this original successful owned encoding.
// The bytes and their canonical pointer remain private to one physical read.
const maxNativeSnapshotEncodingBytes = 1 << 20

type nativeSnapshotEncoding struct {
	definitions *nativeSnapshotDefinitions
	raw         json.RawMessage
}

func (e *nativeSnapshotEncoding) matches(definitions *nativeSnapshotDefinitions) bool {
	return e != nil && e.definitions == definitions && len(e.raw) > 0 && len(e.raw) <= maxNativeSnapshotEncodingBytes
}
