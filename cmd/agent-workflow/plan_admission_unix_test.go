//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"
)

func TestPlanAdmissionCLIRefusesNamedPipeWithoutWaitingForWriter(t *testing.T) {
	const testArg = "-test.run=^TestPlanAdmissionCLIRefusesNamedPipeWithoutWaitingForWriter$"
	// Only this exact owned child argv enters the potentially blocking open.
	// The child starts no processes; the parent owns its deadline and wait.
	if len(os.Args) == 4 && os.Args[1] == testArg && os.Args[2] == "--" {
		var out bytes.Buffer
		err := planAdmissionCommand(t.Context(), []string{"--request", os.Args[3]}, nil, &out)
		report := planCLIReport(t, &out)
		if !errors.Is(err, errPlanRequestRejected) || report.Admitted || !reflect.DeepEqual(report.Diagnostics, []string{"request_unreadable"}) {
			t.Fatal("nonregular request entered inspection", err, report)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "request-pipe")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, executable, testArg, "--", path)
	child.WaitDelay = time.Second
	// CombinedOutput waits and reaps this exact child, including when a blocking
	// open regression requires CommandContext to kill it. No goroutine is left.
	output, err := child.CombinedOutput()
	if child.Process == nil || child.ProcessState == nil {
		t.Fatal("FIFO probe did not complete its owned wait", err)
	}
	var status syscall.WaitStatus
	if pid, waitErr := syscall.Wait4(child.Process.Pid, &status, syscall.WNOHANG, nil); !errors.Is(waitErr, syscall.ECHILD) {
		t.Fatalf("FIFO probe was not already reaped: pid=%d wait=%d error=%v", child.Process.Pid, pid, waitErr)
	}
	if ctx.Err() != nil || err != nil {
		t.Fatalf("FIFO probe failed or exceeded its deadline: %v; context=%v\n%s", err, ctx.Err(), output)
	}
}
