//go:build linux

package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDispatcherRuntimeOwnsInheritedPipeChildren(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, control := range []string{"cancel", "invalid frame", "leader exit", "completion", "caller deadline"} {
		t.Run(control, func(t *testing.T) {
			root, _ := dispatcherFixture(t)
			put(t, root, "host/main.py", `import os, subprocess, sys, time
def dispatch(context, engine):
    pid_file = context["request"]["pid_file"]
    child = """import json, os, sys, time
def start(pid):
    with open('/proc/%d/stat' % pid) as f:
        return f.read().rsplit(')', 1)[1].split()[19]
pid, parent = os.getpid(), os.getppid()
with open(sys.argv[1]+'.new', 'w') as f:
    json.dump({'child':pid,'parent':parent,'child_start':start(pid),'parent_start':start(parent)}, f)
os.replace(sys.argv[1]+'.new', sys.argv[1])
time.sleep(60)
"""
    # Both stdout and stderr stay inherited and open for the child's lifetime.
    subprocess.Popen([sys.executable, '-I', '-S', '-B', '-c', child, pid_file])
    while not os.path.exists(pid_file):
        time.sleep(0.005)
    engine.lookup_request(request_id='child-ready')
    action = context["request"]["action"]
    if action == 'invalid frame':
        # Fault injection deliberately targets the loader's private protocol.
        os.write(engine._call.__func__.__globals__['wire_out'].fileno(), b'{"kind":"invalid"}\n')
        time.sleep(60)
    if action == 'leader exit':
        os._exit(0)
    if action in ('cancel', 'caller deadline'):
        time.sleep(60)
    return {'completed':True}
`)
			p, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			manifest, _ := p.DispatcherManifest("demo")
			pidFile := filepath.Join(t.TempDir(), "owned-child.json")
			request, _ := json.Marshal(map[string]string{"pid_file": pidFile, "action": control})
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			var scopes []DispatchScope
			if control == "caller deadline" {
				tick, clockErr := dispatcherMonotonicNS()
				if clockErr != nil { t.Fatal(clockErr) }
				ownedCtx, ownedCancel, deadlineErr := WithDispatcherCallerEnd(ctx, strconv.FormatInt(tick+int64(3*time.Second), 10))
				if deadlineErr != nil { t.Fatal(deadlineErr) }
				defer ownedCancel()
				ctx = ownedCtx
				hash := sha256.Sum256(request)
				scopes = []DispatchScope{{Version: 1, RequestID: "owned-deadline-fixture", RequestDigest: fmt.Sprintf("%x", hash[:]),
					Skill: "demo", Workspace: t.TempDir(), OriginalRoot: root, OriginalDigest: p.Digest(), HostDigest: manifest.Digest()}}
			}
			var owned struct {
				Child       int    `json:"child"`
				Parent      int    `json:"parent"`
				ChildStart  string `json:"child_start"`
				ParentStart string `json:"parent_start"`
			}
			// Follow the existing sdk guardian cancellation control's pidfd/start
			// identity pattern. Never reopen a numeric PID for later signalling.
			stat := func(pid int) (start, state string, err error) {
				raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
				if err != nil {
					return "", "", err
				}
				end := strings.LastIndexByte(string(raw), ')')
				if end < 0 {
					return "", "", fmt.Errorf("invalid process stat")
				}
				fields := strings.Fields(string(raw[end+1:]))
				if len(fields) < 20 {
					return "", "", fmt.Errorf("short process identity")
				}
				return fields[19], fields[0], nil
			}
			type pinnedProcess struct {
				pid   int
				start string
				fd    int
			}
			var handles []pinnedProcess
			t.Cleanup(func() {
				for _, handle := range handles {
					// The retained descriptor cannot signal a reused/foreign PID.
					_ = unix.PidfdSendSignal(handle.fd, unix.SIGKILL, nil, 0)
					_ = unix.Close(handle.fd)
				}
			})
			calls := 0
			ready := false
			started := time.Now()
			var diagnostic bytes.Buffer
			result, err := p.runDispatcher(ctx, python, "demo", *manifest, request, &diagnostic, func(_ context.Context, call dispatcherCall) (json.RawMessage, error) {
				calls++
				data, readErr := os.ReadFile(pidFile)
				if readErr != nil || json.Unmarshal(data, &owned) != nil || owned.Child <= 0 || owned.Parent <= 0 || owned.ChildStart == "" || owned.ParentStart == "" {
					return nil, fmt.Errorf("owned child did not acknowledge readiness: %s %v", data, readErr)
				}
				for _, identity := range []pinnedProcess{{pid: owned.Child, start: owned.ChildStart}, {pid: owned.Parent, start: owned.ParentStart}} {
					before, state, statErr := stat(identity.pid)
					if statErr != nil || before != identity.start || state == "Z" || state == "X" {
						return nil, fmt.Errorf("original fixture process %d was not live at readiness: %v", identity.pid, statErr)
					}
					fd, openErr := unix.PidfdOpen(identity.pid, 0)
					if openErr != nil {
						return nil, fmt.Errorf("pin original fixture process: %w", openErr)
					}
					after, state, statErr := stat(identity.pid)
					if statErr != nil || after != identity.start || state == "Z" || state == "X" || unix.PidfdSendSignal(fd, 0, nil, 0) != nil {
						_ = unix.Close(fd)
						return nil, fmt.Errorf("original fixture process %d changed during pinning: %v", identity.pid, statErr)
					}
					identity.fd = fd
					handles = append(handles, identity)
				}
				if call.Operation != "lookup_request" || string(call.Payload) != `{"request_id":"child-ready"}` {
					return nil, fmt.Errorf("unexpected readiness call: %+v", call)
				}
				ready = true
				if control == "cancel" {
					cancel()
				}
				return json.RawMessage(`null`), nil
			}, scopes...)
			if elapsed := time.Since(started); elapsed > 4*time.Second {
				t.Fatalf("inherited pipe cleanup exceeded its prompt bound: %v err=%v", elapsed, err)
			}
			if !ready || calls != 1 || len(handles) != 2 {
				t.Fatalf("control did not reach a live owned child: calls=%d err=%v diagnostic=%s", calls, err, &diagnostic)
			}
			if control == "completion" {
				if err != nil || string(result) != `{"completed":true}` {
					t.Fatalf("completion with owned child: %s %v diagnostic=%s", result, err, &diagnostic)
				}
			} else if err == nil {
				t.Fatal("interrupted/invalid/incomplete dispatcher succeeded")
			}
			for _, handle := range handles {
				if start, _, statErr := stat(handle.pid); !os.IsNotExist(statErr) && (statErr != nil || start == handle.start) {
					t.Fatalf("original owned process %d remains after cleanup, including as an unreaped zombie: %v", handle.pid, statErr)
				}
			}
		})
	}
}
