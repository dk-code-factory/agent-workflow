package workflows

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// This writer observes the complete standard encoding without retaining a
// second owning result. A mismatch never interrupts encoding or hides errors.
type nativeCanonicalComparison struct {
	expected  []byte
	offset    int
	different bool
}

func (w *nativeCanonicalComparison) Write(p []byte) (int, error) {
	n := len(p)
	if w.offset < len(w.expected) {
		count := min(len(p), len(w.expected)-w.offset)
		if !bytes.Equal(p[:count], w.expected[w.offset:w.offset+count]) {
			w.different = true
		}
		w.offset += count
		p = p[count:]
	}
	if len(p) != 0 {
		if w.offset != len(w.expected) || len(p) != 1 || p[0] != '\n' {
			w.different = true
		}
		w.offset += len(p)
	}
	return n, nil
}

func nativeCanonicalEncodingEqual(expected []byte, value any) (bool, error) {
	w := nativeCanonicalComparison{expected: expected}
	if err := json.NewEncoder(&w).Encode(value); err != nil {
		return false, err
	}
	return !w.different && w.offset == len(expected)+1, nil
}

// The middle segment is the original successful standard definitions encoding
// held by this unexposed checkpoint. No segment is returned to public callers.
type nativeSnapshotWire struct {
	prefix, definitions, suffix []byte
}

func (w nativeSnapshotWire) bytes() []byte {
	if w.definitions == nil && w.suffix == nil {
		return w.prefix
	}
	out := make([]byte, 0, len(w.prefix)+len(w.definitions)+len(w.suffix))
	out = append(out, w.prefix...)
	out = append(out, w.definitions...)
	return append(out, w.suffix...)
}

func (w nativeSnapshotWire) equal(raw []byte) bool {
	if len(raw) != len(w.prefix)+len(w.definitions)+len(w.suffix) {
		return false
	}
	return bytes.Equal(raw[:len(w.prefix)], w.prefix) &&
		bytes.Equal(raw[len(w.prefix):len(w.prefix)+len(w.definitions)], w.definitions) &&
		bytes.Equal(raw[len(w.prefix)+len(w.definitions):], w.suffix)
}

func (w nativeSnapshotWire) digest() string {
	h := sha256.New()
	h.Write(w.prefix)
	h.Write(w.definitions)
	h.Write(w.suffix)
	return hex.EncodeToString(h.Sum(nil))
}
