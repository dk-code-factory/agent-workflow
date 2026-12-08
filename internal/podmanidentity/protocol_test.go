package podmanidentity

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestIdentityProtocolStrictFrames(t *testing.T) {
	valid := `{"version":1,"kind":"hello","nonce":"abc","end":5}` + "\n"
	for _, test := range []struct {
		name, raw string
		valid     bool
	}{
		{"valid", valid, true},
		{"duplicate", strings.Replace(valid, `"version":1`, `"version":1,"version":1`, 1), false},
		{"unknown", strings.Replace(valid, `"version":1`, `"extra":0,"version":1`, 1), false},
		{"trailing", strings.TrimSpace(valid) + ` {}` + "\n", false},
		{"array", "[]\n", false},
		{"wrong-type", strings.Replace(valid, `"end":5`, `"end":"5"`, 1), false},
		{"no-newline", strings.TrimSpace(valid), false},
		{"oversized", strings.Repeat(" ", MaxBytes) + valid, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var value Hello
			err := Read(bufio.NewReaderSize(strings.NewReader(test.raw), MaxBytes+1), &value)
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v err=%v", test.valid, err)
			}
		})
	}
}

func TestIdentityProtocolKeepsBufferedTrailingData(t *testing.T) {
	var output bytes.Buffer
	if err := Write(&output, Ack{1, "read", "nonce"}); err != nil {
		t.Fatal(err)
	}
	output.WriteString("unowned")
	r := bufio.NewReader(&output)
	var ack Ack
	if err := Read(r, &ack); err != nil {
		t.Fatal(err)
	}
	trailing, err := io.ReadAll(r)
	if err != nil || string(trailing) != "unowned" {
		t.Fatal(string(trailing), err)
	}
	if err := Write(io.Discard, Result{Hostname: strings.Repeat("x", MaxBytes)}); err == nil {
		t.Fatal("oversized response accepted")
	}
}
