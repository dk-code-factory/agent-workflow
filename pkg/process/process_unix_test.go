//go:build linux || darwin

package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestConfigureCancellationDoesNotUseRecycledGroupNumber(t *testing.T) {
	victim := exec.Command("sleep", "300")
	victim.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = victim.Process.Kill(); _ = victim.Wait() }()
	cmd := exec.CommandContext(context.Background(), "true")
	Configure(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	// Model the old numeric identity being reused by a separate owned fixture.
	// os.Process still knows the original child was reaped; numeric killpg does not.
	cmd.Process.Pid = victim.Process.Pid
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("late cancellation signaled a recycled group: %v", err)
	}
	if err := victim.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal("unrelated fixture was signaled", err)
	}
}

func TestGuardianLateCancellationDoesNotUseCommandProcessNumber(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "true")
	cleanup, err := Supervise(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	// The cancellation capability is the guardian's private pipe, so it remains
	// harmless even when Cmd.Process no longer identifies an owned live process.
	cmd.Process = nil
	if err := cmd.Cancel(); err != nil {
		t.Fatal(err)
	}
}
