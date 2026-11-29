//go:build linux || darwin

package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

func TestPlanAdmissionCLIRefusesNamedPipeWithoutWaitingForWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request-pipe")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := planAdmissionCommand(t.Context(), []string{"--request", path}, nil, &out)
	report := planCLIReport(t, &out)
	if !errors.Is(err, errPlanRequestRejected) || report.Admitted || !reflect.DeepEqual(report.Diagnostics, []string{"request_unreadable"}) {
		t.Fatal("nonregular request entered inspection", err, report)
	}
}
