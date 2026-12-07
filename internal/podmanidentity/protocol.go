// Package podmanidentity contains the fixed engine self-probe protocol. It does
// not accept commands, environment queries, or a caller-selected executable.
package podmanidentity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

const Mode = "__podman_identity_probe_v1"
const MaxBytes = 4096

type Opening struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	PID     int    `json:"pid"`
	Birth   uint64 `json:"birth"`
}
type Hello struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Nonce   string `json:"nonce"`
	End     int64  `json:"end"`
}
type Ready struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Nonce   string `json:"nonce"`
	PID     int    `json:"pid"`
	Birth   uint64 `json:"birth"`
}
type Result struct {
	Version   int    `json:"version"`
	Kind      string `json:"kind"`
	Nonce     string `json:"nonce"`
	Hostname  string `json:"hostname"`
	GraphRoot string `json:"graph_root"`
}
type Ack struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Nonce   string `json:"nonce"`
}

// Read requires a single bounded flat object, without duplicate/unknown fields.
// The same buffered reader must be retained through the final EOF check.
func Read(r *bufio.Reader, dst any) error {
	line, err := r.ReadSlice('\n')
	if err != nil || len(line) > MaxBytes {
		return fmt.Errorf("invalid Podman identity frame")
	}
	d := json.NewDecoder(bytes.NewReader(line))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return fmt.Errorf("invalid Podman identity object")
	}
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return fmt.Errorf("duplicate Podman identity field")
		}
		seen[key] = true
		var raw json.RawMessage
		if err = d.Decode(&raw); err != nil {
			return err
		}
	}
	if _, err = d.Token(); err != nil {
		return err
	}
	if _, err = d.Token(); err != io.EOF {
		return fmt.Errorf("trailing Podman identity data")
	}
	d = json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	return d.Decode(dst)
}

func Write(w io.Writer, value any) error {
	b, err := json.Marshal(value)
	if err != nil || len(b)+1 > MaxBytes {
		return fmt.Errorf("oversized Podman identity frame")
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
