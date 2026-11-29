//go:build linux

package process

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManagedContainerAliasRejectionEvidence(t *testing.T) {
	root := t.TempDir()
	image := filepath.Join(root, "original")
	raw := []byte("owned executable bytes, never executed")
	if err := os.WriteFile(image, raw, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink("/bin/true", alias); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	size := int64(len(raw))
	token := "0123456789abcdef0123456789abcdef"
	file, rejection := openContainerImage(alias, digest, size)
	if file != nil || !errors.Is(rejection, ErrManagedContainerAlias) {
		t.Fatal("real symlink verifier did not produce rejection", file, rejection)
	}
	encode := func(err error) []byte {
		var output bytes.Buffer
		fmt.Fprintln(&output, managedContainerLifetimeFailure)
		writeManagedImageRejection(&output, err, token)
		return output.Bytes()
	}
	witness := encode(rejection)
	var actual *managedContainerAliasError
	if !errors.As(rejection, &actual) {
		t.Fatal("missing actual verifier error")
	}
	if bytes.Contains(witness, []byte(root)) || bytes.Contains(witness, []byte(token)) || bytes.Contains(witness, []byte(actual.cause.Error())) {
		t.Fatal("guardian diagnostic disclosed private verifier data")
	}
	for _, scenario := range []string{"symlink", "setup", "lifetime", "missing-image", "digest", "executed-alias-EOF", "foreign-owner", "foreign-image", "foreign-size", "truncated", "duplicate", "malformed", "unknown-field", "duplicate-field", "wrong-reason", "oversized", "extra-output"} {
		t.Run(scenario, func(t *testing.T) {
			observed := append([]byte(nil), witness...)
			wantToken, wantDigest, wantSize := token, digest, size
			switch scenario {
			case "setup":
				err := CheckContainerMounts(filepath.Join(root, "missing-workspace"), root, false)
				if err == nil {
					t.Fatal("unrelated missing-workspace prerequisite unexpectedly succeeded")
				}
				observed = encode(err)
			case "lifetime":
				_, err := readLifetime(filepath.Join(root, "missing-lease"), token)
				if err == nil {
					t.Fatal("unrelated missing lifetime prerequisite unexpectedly succeeded")
				}
				observed = encode(err)
			case "missing-image":
				file, err := openContainerImage(filepath.Join(root, "missing-image"), digest, size)
				if file != nil {
					file.Close()
					t.Fatal("missing image unexpectedly opened")
				}
				if err == nil {
					t.Fatal("missing image has no actual verifier error")
				}
				observed = encode(err)
			case "digest":
				file, err := openContainerImage(image, strings.Repeat("0", 64), size)
				if file != nil {
					file.Close()
					t.Fatal("wrong digest unexpectedly opened")
				}
				if err == nil {
					t.Fatal("digest rejection has no actual verifier error")
				}
				observed = encode(err)
			case "executed-alias-EOF":
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, alias)
				cmd.WaitDelay = time.Second
				output, err := cmd.Output()
				if err != nil || len(output) != 0 || ctx.Err() != nil {
					t.Fatal("executed alias did not reach ordinary empty startup", err, output)
				}
				_, eof := bytes.NewReader(output).ReadByte()
				if !errors.Is(eof, io.EOF) {
					t.Fatal("executed alias did not produce initialize EOF", eof)
				}
				observed = encode(eof)
			case "foreign-owner":
				wantToken = strings.Repeat("f", 32)
			case "foreign-image":
				wantDigest = strings.Repeat("0", 64)
			case "foreign-size":
				wantSize++
			case "truncated":
				observed = observed[:len(observed)-1]
			case "duplicate":
				observed = append(observed, witness...)
			case "malformed":
				observed = bytes.Replace(observed, []byte(`{"reason"`), []byte(`{broken"reason"`), 1)
			case "unknown-field":
				observed = bytes.Replace(observed, []byte(`{"reason"`), []byte(`{"phase":"startup","reason"`), 1)
			case "duplicate-field":
				observed = bytes.Replace(observed, []byte(`{"reason"`), []byte(`{"reason":"symlink","reason"`), 1)
			case "wrong-reason":
				observed = bytes.Replace(observed, []byte(`"symlink"`), []byte(`"lifetime"`), 1)
			case "oversized":
				observed = append(bytes.Repeat([]byte("x"), 4096), observed...)
			case "extra-output":
				observed = append(observed, []byte("unrelated startup diagnostic\n")...)
			}
			err := ManagedContainerImageRejection(observed, wantToken, wantDigest, wantSize)
			if errors.Is(err, ErrManagedContainerAlias) != (scenario == "symlink") {
				t.Fatal("wrong production rejection classification", scenario, err)
			}
		})
	}
}
