//go:build linux

package runtimeexec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCapturedSourceActualOwnerMutationRefuses(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "podman", "unshare", executable, "-test.run=^TestCapturedSourceOwnerNamespaceChild$", "-test.count=1")
	command.Env = append(os.Environ(), "ENGINE_SOURCE_OWNER_TEST_ROOT="+root)
	raw, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(raw), "actual-owner-mutation-refused") {
		t.Fatalf("real mapped owner control failed (no skip): %v\n%s", err, raw)
	}
}

func TestCapturedSourceOwnerNamespaceChild(t *testing.T) {
	root := os.Getenv("ENGINE_SOURCE_OWNER_TEST_ROOT")
	if root == "" {
		return
	}
	if os.Getuid() != 0 {
		t.Fatal("private mapped root required")
	}
	path := filepath.Join(root, "files")
	if err := os.Mkdir(path, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(path, 0755)
	ctx := WithBinding(t.Context(), Binding{Journal: &apiJournal{}, RunID: "run", Generation: 1, Owner: "owner"})
	source, err := OpenCapturedSource(ctx, ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err = os.Chown(path, 1, -1); err != nil {
		t.Fatal(err)
	}
	defer os.Chown(path, 0, -1)
	if _, err = source.pathFor(ctx); err == nil {
		t.Fatal("actual source owner change accepted")
	}
	fmt.Println("actual-owner-mutation-refused")
}
