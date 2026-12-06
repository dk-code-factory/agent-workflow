package containerapi

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func podmanWaitFixture(t *testing.T, mode, endpoint string) (*podmanRuntime, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	encoded, _ := json.Marshal(root)
	script := filepath.Join(root, "podman")
	source := `#!` + python + `
import json, os, pathlib, sys, time
root = pathlib.Path(` + string(encoded) + `)
with (root / "calls.jsonl").open("a") as output:
    output.write(json.dumps({"args":sys.argv[1:],"selection":os.environ.get("HELD_SELECTION")})+"\n")
mode = os.environ["WAIT_FIXTURE_MODE"]
if mode == "unsupported":
    print("unknown flag: --interval", file=sys.stderr)
    sys.exit(125)
if mode == "blocked":
    (root / "started").write_text("yes")
    while True:
        time.sleep(.01)
print(mode)
`
	if err = os.WriteFile(script, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	runtime, err := openPodman(Selection{Transport: PodmanCLI, Executable: script, Endpoint: endpoint,
		Environment: []string{"PATH=" + os.Getenv("PATH"), "HELD_SELECTION=original", "WAIT_FIXTURE_MODE=" + mode}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime, root
}

func assertSinglePodmanWait(t *testing.T, root, endpoint, id string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("completion wait retried or changed selection: %s", raw)
	}
	var call struct {
		Args      []string `json:"args"`
		Selection string   `json:"selection"`
	}
	if err = json.Unmarshal([]byte(lines[0]), &call); err != nil {
		t.Fatal(err)
	}
	expected := []string{"wait", "--interval", "10ms", id}
	if endpoint != "" {
		expected = append([]string{"--remote", "--url", endpoint}, expected...)
	}
	if !reflect.DeepEqual(call.Args, expected) || call.Selection != "original" {
		t.Fatalf("wait changed held ID, selection or completion observation: %#v", call)
	}
}

func TestPodmanWaitUsesFixedCadenceAndAuthoritativeExit(t *testing.T) {
	id := strings.Repeat("b", 64)
	for _, endpoint := range []string{"", "unix:///private/retained-podman.sock"} {
		for _, code := range []string{"0", "7", "125", "255"} {
			t.Run(endpoint+"/"+code, func(t *testing.T) {
				runtime, root := podmanWaitFixture(t, code, endpoint)
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				actual, err := runtime.Wait(ctx, id)
				if err != nil || code != strconv.Itoa(actual) {
					t.Fatalf("runtime workload status changed: %d %v", actual, err)
				}
				assertSinglePodmanWait(t, root, endpoint, id)
			})
		}
	}
}

func TestPodmanWaitRefusesMalformedStatusAndUnsupportedInterval(t *testing.T) {
	id := strings.Repeat("c", 64)
	for _, mode := range []string{"not-an-exit-code", "0\n7", "unsupported"} {
		t.Run(mode, func(t *testing.T) {
			runtime, root := podmanWaitFixture(t, mode, "")
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if _, err := runtime.Wait(ctx, id); err == nil {
				t.Fatal("invalid or unsupported runtime wait became success")
			}
			assertSinglePodmanWait(t, root, "", id)
		})
	}
}

func TestPodmanWaitEndedCallerDoesNotInvokeRuntime(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(strconv.FormatBool(expired), func(t *testing.T) {
			runtime, root := podmanWaitFixture(t, "0", "")
			ctx, cancel := context.WithCancel(t.Context())
			if expired {
				cancel()
				ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			} else {
				cancel()
			}
			defer cancel()
			if _, err := runtime.Wait(ctx, strings.Repeat("d", 64)); err == nil {
				t.Fatal("ended caller wait became success")
			}
			if _, err := os.Stat(filepath.Join(root, "calls.jsonl")); !os.IsNotExist(err) {
				t.Fatal("ended caller wait launched runtime", err)
			}
		})
	}
}

func TestPodmanWaitCancellationStopsPendingRuntimeWithoutRetry(t *testing.T) {
	runtime, root := podmanWaitFixture(t, "blocked", "")
	id := strings.Repeat("e", 64)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := runtime.Wait(ctx, id); done <- err }()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(root, "started")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("scripted wait failed to start", ctx.Err())
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("interrupted runtime wait became success")
		}
	case <-time.After(time.Second):
		t.Fatal("runtime wait outlived canceled caller")
	}
	assertSinglePodmanWait(t, root, "", id)
}
