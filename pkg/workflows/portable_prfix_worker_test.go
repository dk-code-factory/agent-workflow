package workflows

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

type portableHelperWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
	input  io.WriteCloser
	output *bufio.Scanner
	slot   chan struct{}
}

func startPortableHelperWorker(t *testing.T, helper string) (*portableHelperWorker, error) {
	if runtime.GOOS == "windows" {
		t.Skip("portable helper fork fixture requires Unix")
	}
	// Register the subprocess source with Go's test cache; subprocess file
	// reads alone would allow a changed worker to reuse an old success.
	source, err := os.ReadFile("testdata/portable_helper_worker.py")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	worker := &portableHelperWorker{cancel: cancel, done: make(chan struct{}), slot: make(chan struct{}, 1)}
	cmd := exec.CommandContext(ctx, "python3", "-I", "-B", "-u", "-c", string(source), filepath.Dir(helper))
	cleanup, err := process.Supervise(cmd)
	if err != nil {
		cancel()
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			cleanup()
		}
	}()
	cmd.WaitDelay = time.Second
	cmd.Stderr = os.Stderr
	if worker.input, err = cmd.StdinPipe(); err != nil {
		cancel()
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		worker.input.Close()
		return nil, err
	}
	worker.output = bufio.NewScanner(output)
	worker.output.Buffer(make([]byte, 64<<10), 4<<20)
	if err := cmd.Start(); err != nil {
		cancel()
		worker.input.Close()
		output.Close()
		return nil, err
	}
	started = true
	go func() { _ = cmd.Wait(); cleanup(); close(worker.done) }()
	t.Cleanup(func() { cancel(); <-worker.done })
	return worker, nil
}

func (w *portableHelperWorker) command(ctx context.Context, arguments []string, input []byte, directory string, environment []string) ([]byte, []byte, int) {
	select {
	case w.slot <- struct{}{}:
		defer func() { <-w.slot }()
	case <-ctx.Done():
		return nil, []byte(ctx.Err().Error()), 1
	}
	// Cancellation kills the private worker process group, including its active
	// fork and grandchildren. A failed worker never falls back and repeats work.
	stop := context.AfterFunc(ctx, w.cancel)
	defer stop()
	env := map[string]string{}
	for _, item := range append(os.Environ(), environment...) {
		if name, value, ok := strings.Cut(item, "="); ok {
			env[name] = value
		}
	}
	request := struct {
		Arguments   []string          `json:"arguments"`
		Input       []byte            `json:"input"`
		Directory   string            `json:"directory"`
		Environment map[string]string `json:"environment"`
	}{arguments, input, directory, env}
	if err := json.NewEncoder(w.input).Encode(request); err != nil {
		return nil, []byte(err.Error()), 1
	}
	if !w.output.Scan() {
		return nil, []byte(fmt.Sprintf("portable helper worker stopped: %v", w.output.Err())), 1
	}
	var result struct {
		Output, Logs []byte
		Code         int
	}
	if err := json.Unmarshal(w.output.Bytes(), &result); err != nil {
		return nil, []byte(err.Error()), 1
	}
	return result.Output, result.Logs, result.Code
}

// Keep the real Docker protocol, guardians, helper entry point and fresh fork
// per operation. Only repeated interpreter startup/imports are shared. The
// worker is scoped to the exact captured helper path, never the workspace copy.
func portableFixtureHelperWorkers(t *testing.T, docker *workflowDocker) {
	t.Helper()
	var mu sync.Mutex
	workers := map[string]*portableHelperWorker{}
	docker.hostCommand = func(ctx context.Context, argv []string, input []byte, directory string, environment []string) ([]byte, []byte, int, bool) {
		if runtime.GOOS == "windows" || len(argv) != 4 || argv[0] != "python3" || argv[1] != "-B" || filepath.Base(argv[2]) != "action.py" {
			return nil, nil, 0, false
		}
		mu.Lock()
		worker := workers[argv[2]]
		if worker == nil {
			var err error
			worker, err = startPortableHelperWorker(t, argv[2])
			if err != nil {
				mu.Unlock()
				return nil, []byte(err.Error()), 1, true
			}
			workers[argv[2]] = worker
		}
		mu.Unlock()
		out, logs, code := worker.command(ctx, argv[3:], input, directory, environment)
		return out, logs, code, true
	}
}

func TestPortableHelperWorkerIsolatesInvocationsAndFailure(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "action.py")
	if err := os.WriteFile(helper, []byte(`import json, os, sys
counter = 0
def main():
    global counter
    counter += 1
    if sys.argv[1] == 'fail':
        raise ValueError('fixture failure')
    print(json.dumps({'counter': counter, 'pid': os.getpid(), 'value': os.environ['AW_WORKER_VALUE'],
                      'directory': os.getcwd(), 'argument': sys.argv[1], 'input': sys.stdin.read()}))
`), 0600); err != nil {
		t.Fatal(err)
	}
	worker, err := startPortableHelperWorker(t, helper)
	if err != nil {
		t.Fatal(err)
	}
	lastPID := float64(0)
	for _, value := range []string{"first", "second", "fail", "after-failure"} {
		directory := t.TempDir()
		out, logs, code := worker.command(t.Context(), []string{value}, []byte("original input"), directory, []string{"AW_WORKER_VALUE=" + value})
		if value == "fail" {
			if code != 1 || !strings.Contains(string(logs), "fixture failure") || len(out) != 0 {
				t.Fatal("helper failure was not preserved", code, string(logs), string(out))
			}
			continue
		}
		var got map[string]any
		if code != 0 || len(logs) != 0 || json.Unmarshal(out, &got) != nil {
			t.Fatal("helper request failed", code, string(logs), string(out))
		}
		physical, err := filepath.EvalSymlinks(directory)
		if err != nil {
			t.Fatal(err)
		}
		if got["counter"] != float64(1) || got["pid"] == lastPID || got["value"] != value || got["argument"] != value || got["input"] != "original input" || got["directory"] != physical {
			t.Fatal("fork retained another invocation's state or lost inputs", got)
		}
		lastPID = got["pid"].(float64)
	}
}

func TestPortableHelperWorkerCancellationJoinsProcess(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "action.py")
	if err := os.WriteFile(helper, []byte(`import pathlib, sys, time
def main():
    pathlib.Path(sys.stdin.read()).write_text('ready')
    time.sleep(60)
`), 0600); err != nil {
		t.Fatal(err)
	}
	worker, err := startPortableHelperWorker(t, helper)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan int, 1)
	go func() {
		_, _, code := worker.command(ctx, []string{"block"}, []byte(marker), filepath.Dir(helper), nil)
		result <- code
	}()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("helper did not reach blocking operation")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case code := <-result:
		if code == 0 {
			t.Fatal("canceled helper returned success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled helper did not stop")
	}
	select {
	case <-worker.done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker process was not joined")
	}
	// An uncertain/canceled operation must not silently restart the worker.
	second := filepath.Join(t.TempDir(), "must-not-start")
	if _, _, code := worker.command(t.Context(), []string{"block"}, []byte(second), filepath.Dir(helper), nil); code == 0 {
		t.Fatal("canceled worker accepted another operation")
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatal("canceled worker dispatched a replacement", err)
	}
}

func TestPortableHelperWorkersKeepCapturedSourcesSeparate(t *testing.T) {
	docker := &workflowDocker{}
	portableFixtureHelperWorkers(t, docker)
	for _, source := range []string{"first", "second"} {
		directory := t.TempDir()
		helper := filepath.Join(directory, "action.py")
		if err := os.WriteFile(helper, []byte("def main():\n    print("+fmt.Sprintf("%q", source)+")\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			out, logs, code, handled := docker.hostCommand(t.Context(), []string{"python3", "-B", helper, "invoke"}, nil, directory, nil)
			if !handled || code != 0 || len(logs) != 0 || strings.TrimSpace(string(out)) != source {
				t.Fatal("worker reused another captured helper", handled, code, string(logs), string(out))
			}
		}
	}
}

func TestPortableHelperWorkerCapturesNativeStreams(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "action.py")
	if err := os.WriteFile(helper, []byte(`import os
def main():
    os.write(1, b'native output:' + os.read(0, 4096))
    os.write(2, b'native error')
`), 0600); err != nil {
		t.Fatal(err)
	}
	worker, err := startPortableHelperWorker(t, helper)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, logs, code := worker.command(ctx, []string{"streams"}, []byte("original stdin"), filepath.Dir(helper), nil)
	if code != 0 || string(out) != "native output:original stdin" || string(logs) != "native error" {
		t.Fatal("native streams escaped helper capture", code, string(out), string(logs))
	}
}

func TestPortableHelperWorkerBoundsNativeOutputAndKeepsServing(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "action.py")
	if err := os.WriteFile(helper, []byte(`import os, sys
def main():
    if sys.argv[1] == 'flood':
        for _ in range(512):
            os.write(1, b'x' * 4096)
            os.write(2, b'y' * 4096)
    else:
        print('next request')
`), 0600); err != nil {
		t.Fatal(err)
	}
	worker, err := startPortableHelperWorker(t, helper)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, logs, code := worker.command(ctx, []string{"flood"}, nil, filepath.Dir(helper), nil)
	if code == 0 || len(out) > (1<<20)+1 || !strings.Contains(string(logs), "capture exceeds") {
		t.Fatal("oversized native output was not bounded", code, len(out), string(logs))
	}
	out, logs, code = worker.command(ctx, []string{"next"}, nil, filepath.Dir(helper), nil)
	if code != 0 || len(logs) != 0 || string(out) != "next request\n" {
		t.Fatal("output overflow blocked the next isolated request", code, string(out), string(logs))
	}
}
