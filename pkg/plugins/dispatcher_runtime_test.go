package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

func TestDispatcherRuntimeRetainedIsolatedClosure(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("deterministic dispatcher controls require Python 3.11+", err)
	}
	root, _ := dispatcherFixture(t)
	put(t, root, "host/main.py", `import json, os, subprocess, sys
from lib.helper import stage
def dispatch(context, engine):
    print("developer diagnostic")
    os.write(1, b"descriptor diagnostic\n")
    subprocess.run([sys.executable, "-I", "-S", "-B", "-c", "print('subprocess diagnostic')"], check=True)
    assert sys.flags.isolated and sys.flags.no_site and sys.dont_write_bytecode
    assert context["module_root"] == "host"
    assert context["request"]["value"] == "original"
    assert len(context["package_digest"]) == len(context["host_digest"]) == 64
    try:
        engine._files["host/lib/helper.py"] = b"changed"
        raise AssertionError("mutable captured source map")
    except TypeError:
        pass
    return {"stage": stage(), "data": json.loads(engine.read_asset("host/data/settings.json"))}
`)
	relocated := root + " relocated read only"
	if err = os.Rename(root, relocated); err != nil {
		t.Fatal(err)
	}
	root = relocated
	restore := func() {
		_ = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(name, 0755)
			}
			return err
		})
	}
	t.Cleanup(func() { restore(); _ = os.RemoveAll(root) })
	if err = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.Chmod(name, 0555)
		}
		return os.Chmod(name, 0444)
	}); err != nil {
		t.Fatal(err)
	}
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, _ := p.DispatcherManifest("demo")
	// Hostile cwd/environment must not supply stdlib, dependencies or startup code.
	target := t.TempDir()
	for _, name := range []string{"json.py", "sitecustomize.py", "usercustomize.py", "lib/helper.py"} {
		put(t, target, name, "raise RuntimeError('target module executed')\n")
	}
	t.Chdir(target)
	t.Setenv("PYTHONPATH", target)
	t.Setenv("PYTHONHOME", target)
	var diagnostic bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := p.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{"value":"original"}`), &diagnostic, nil)
	if err != nil || string(result) != `{"stage":"retained","data":{"mode":"review"}}` {
		t.Fatalf("retained isolated execution: %s, %v, %s", result, err, &diagnostic)
	}
	if !strings.Contains(diagnostic.String(), "developer diagnostic") || !strings.Contains(diagnostic.String(), "descriptor diagnostic") || !strings.Contains(diagnostic.String(), "subprocess diagnostic") {
		t.Fatal("developer stdout was not separated from protocol")
	}
	if err = filepath.WalkDir(root, func(name string, _ fs.DirEntry, err error) error {
		if strings.Contains(name, "__pycache__") {
			t.Fatal("runtime wrote bytecode to installation", name)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after, err := Capture(root)
	if err != nil || p.Digest() != after.Digest() {
		t.Fatal("runtime changed read-only package", err)
	}
	restore()
	if err = os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	retained, err := p.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{"value":"original"}`), &diagnostic, nil)
	if err != nil || !bytes.Equal(result, retained) {
		t.Fatalf("installation removal changed retained execution: %s %v", retained, err)
	}
}

func TestDispatcherRuntimeRejectsBeforeHostEffects(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []string{"stdlib collision", "builtin collision", "ambiguous", "namespace conflict", "outside root", "dependency syntax", "undeclared import", "undeclared native import", "undeclared data", "escaping data", "missing contract", "manifest changed", "captured source changed", "captured mode changed", "invalid request", "oversized request"} {
		t.Run(failure, func(t *testing.T) {
			root, d := dispatcherFixture(t)
			body := "def dispatch(context, engine):\n    return engine.start(intent={})\n"
			switch failure {
			case "stdlib collision", "builtin collision":
				name := "host/json.py"
				if failure == "builtin collision" {
					name = "host/sys.py"
				}
				d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, name)
				put(t, root, name, "raise RuntimeError('collision executed')\n")
			case "ambiguous":
				d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, "host/lib.py", "host/lib/__init__.py")
				put(t, root, "host/lib.py", "")
				put(t, root, "host/lib/__init__.py", "")
			case "namespace conflict":
				d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, "host/lib.py")
				put(t, root, "host/lib.py", "")
			case "outside root":
				d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, "outside.py")
				put(t, root, "outside.py", "")
			case "dependency syntax":
				put(t, root, "host/lib/helper.py", "def invalid syntax\n")
			case "undeclared import":
				body = "import undeclared\n" + body
			case "undeclared native import":
				put(t, root, "host/undeclared_native.so", "not executable")
				body = "import undeclared_native\n" + body
			case "undeclared data":
				body = "def dispatch(context, engine):\n    engine.read_asset('host/undeclared.py')\n    return engine.start(intent={})\n"
			case "escaping data":
				body = "def dispatch(context, engine):\n    engine.read_asset('host/data/../main.py')\n    return engine.start(intent={})\n"
			case "missing contract":
				body = "value = 1\n"
			}
			put(t, root, "host/main.py", body)
			writeDispatcherDescriptor(t, root, d)
			p, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			manifest, _ := p.DispatcherManifest("demo")
			if failure == "captured source changed" || failure == "captured mode changed" {
				if failure == "captured source changed" {
					put(t, root, "host/lib/helper.py", "raise RuntimeError('changed source')\n")
				} else if err = os.Chmod(filepath.Join(root, "host/lib/helper.py"), 0700); err != nil {
					t.Fatal(err)
				}
				p, err = Capture(root)
				if err != nil {
					t.Fatal(err)
				}
			}
			request := json.RawMessage(`{}`)
			switch failure {
			case "manifest changed":
				manifest.ModuleRoot = "different"
			case "invalid request":
				request = json.RawMessage(`{} {}`)
			case "oversized request":
				request = json.RawMessage(`"` + strings.Repeat("x", dispatcherFrameLimit) + `"`)
			}
			calls := 0
			var diagnostic bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err = p.runDispatcher(ctx, python, "demo", *manifest, request, &diagnostic, func(context.Context, dispatcherCall) (json.RawMessage, error) {
				calls++
				return json.RawMessage(`{}`), nil
			})
			if err == nil || calls != 0 {
				t.Fatalf("failed to reject before engine effect: calls=%d err=%v diagnostic=%s", calls, err, &diagnostic)
			}
		})
	}
}

func TestDispatcherRuntimeRejectsAvailableUndeclaredImports(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := dispatcherFixture(t)
	put(t, root, "host/main.py", "import host_only_dependency\ndef dispatch(context, engine):\n    return engine.start(intent={})\n")
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := p.DispatcherManifest("demo")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := p.dispatcherPayload("demo", *manifest, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	host := t.TempDir()
	put(t, host, "host_only_dependency.py", "raise RuntimeError('host dependency executed')\n")
	// Model an extra file on a trusted interpreter search path without changing
	// the installed interpreter. Prove PathFinder can resolve that actual file.
	bootstrap := `import importlib.machinery, os, sys
host = sys.argv.pop()
sys.path.insert(0, host)
spec = importlib.machinery.PathFinder.find_spec("host_only_dependency")
assert spec is not None and spec.origin == os.path.join(host, "host_only_dependency.py")
` + dispatcherRunner
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", "-S", "-B", "-c", bootstrap, strconv.Itoa(len(payload)), host)
	cleanup, err := process.Supervise(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	cmd.WaitDelay = 3 * time.Second
	var diagnostic bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(append(payload, '\n')), &diagnostic
	output, err := cmd.Output()
	if err == nil || len(output) != 0 || !strings.Contains(diagnostic.String(), "dispatcher import is not declared: host_only_dependency") || strings.Contains(diagnostic.String(), "host dependency executed") {
		t.Fatalf("available undeclared import reached host/protocol effects: %q %v %s", output, err, &diagnostic)
	}
}

func TestDispatcherRuntimeClosedFramesAndNoAutomaticRetry(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, control := range []string{"lookup", "uncertain start", "unknown operation", "unknown field", "trailing JSON", "oversized frame", "post-completion frame", "no completion", "interrupted", "oversized response"} {
		t.Run(control, func(t *testing.T) {
			root, _ := dispatcherFixture(t)
			body := "def dispatch(context, engine):\n    return engine.lookup_request(request_id='original')\n"
			switch control {
			case "uncertain start":
				body = "def dispatch(context, engine):\n    return engine.start(intent={'request_id':'original'})\n"
			case "unknown operation":
				body = "def dispatch(context, engine):\n    return engine._call('shell', {'argv':['true']})\n"
			case "unknown field", "trailing JSON", "oversized frame", "post-completion frame":
				frame := `{"kind":"call","call":{"version":1,"operation":"lookup_request","payload":{}},"unexpected":true}`
				if control == "trailing JSON" {
					frame = `{} {}`
				} else if control == "oversized frame" {
					frame = strings.Repeat("x", dispatcherFrameLimit+1)
				} else if control == "post-completion frame" {
					frame = "{\"kind\":\"result\",\"result\":null}\n{\"kind\":\"result\",\"result\":null}"
				}
				// Inject into the reserved protocol descriptor deliberately; fd 1
				// now carries only diagnostics, including subprocess output.
				quoted, _ := json.Marshal(frame + "\n")
				body = fmt.Sprintf("import os\ndef dispatch(context, engine):\n    os.write(engine._call.__func__.__globals__['wire_out'].fileno(), %s.encode())\n", quoted)
			case "no completion":
				body = "import os\ndef dispatch(context, engine):\n    os._exit(0)\n"
			case "interrupted":
				body = "import threading\ndef dispatch(context, engine):\n    engine.lookup_request(request_id='original')\n    threading.Event().wait()\n"
			}
			put(t, root, "host/main.py", body)
			p, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			manifest, _ := p.DispatcherManifest("demo")
			calls := 0
			var diagnostic bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := p.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{}`), &diagnostic, func(_ context.Context, call dispatcherCall) (json.RawMessage, error) {
				calls++
				if control == "uncertain start" {
					return nil, fmt.Errorf("uncertain start; lookup original request before any decision")
				}
				if control == "oversized response" {
					return json.RawMessage(`"` + strings.Repeat("x", dispatcherFrameLimit) + `"`), nil
				}
				if call.Operation != "lookup_request" || string(call.Payload) != `{"request_id":"original"}` {
					t.Fatalf("incorrect lookup: %+v", call)
				}
				if control == "interrupted" {
					if ctx.Err() != nil {
						t.Fatal("dispatcher entry missed startup deadline", ctx.Err())
					}
					cancel()
				}
				return json.RawMessage(`{"run_id":"retained"}`), nil
			})
			if control == "lookup" {
				if err != nil || calls != 1 || string(result) != `{"run_id":"retained"}` {
					t.Fatalf("lookup: %s %v calls=%d diagnostic=%s", result, err, calls, &diagnostic)
				}
			} else {
				wantCalls := 0
				if control == "uncertain start" || control == "oversized response" || control == "interrupted" {
					wantCalls = 1
				}
				if control == "interrupted" && ctx.Err() != context.Canceled {
					t.Fatal("dispatcher was not canceled after entry", ctx.Err())
				}
				if err == nil || calls != wantCalls {
					t.Fatalf("protocol rejection/no retry: err=%v calls=%d diagnostic=%s", err, calls, &diagnostic)
				}
			}
		})
	}
}

func TestDispatcherRuntimeEntryModuleRegistry(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, control := range []string{"quoted annotation", "captured module aliases", "captured namespace", "captured main module", "captured main namespace"} {
		t.Run(control, func(t *testing.T) {
			root, d := dispatcherFixture(t)
			body := `from dataclasses import dataclass
from email.message import Message
import sys
assert Message()["Subject"] is None
@dataclass
class Options:
    mode: "str"
def dispatch(context, engine):
    assert sys.modules[Options.__module__].Options is Options
    return {"mode": Options("review").mode}
`
			if control == "captured module aliases" {
				for _, name := range []string{"__dispatcher__", "__dispatcher___"} {
					file := "host/" + name + ".py"
					d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, file)
					put(t, root, file, "value = 'captured'\n")
				}
				body = "import __dispatcher__, __dispatcher___\nassert __dispatcher__.value == __dispatcher___.value == 'captured'\n" + body
			} else if control == "captured namespace" {
				d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, "host/__dispatcher__/helper.py")
				put(t, root, "host/__dispatcher__/helper.py", "value = 'namespace'\n")
				body = "from __dispatcher__ import helper\nassert helper.value == 'namespace'\n" + body
			} else if control == "captured main module" {
				d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, "host/__main__.py")
				put(t, root, "host/__main__.py", "value = 'startup replacement'\n")
				body = "import __main__\nassert __main__.value == 'startup replacement'\n" + body
			} else if control == "captured main namespace" {
				d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, "host/__main__/helper.py")
				put(t, root, "host/__main__/helper.py", "value = 'startup namespace'\n")
				body = "from __main__ import helper\nassert helper.value == 'startup namespace'\n" + body
			}
			put(t, root, "host/main.py", body)
			writeDispatcherDescriptor(t, root, d)
			p, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := p.DispatcherManifest("demo")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			var diagnostic bytes.Buffer
			calls := 0
			result, err := p.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{}`), &diagnostic, func(context.Context, dispatcherCall) (json.RawMessage, error) {
				calls++
				return nil, fmt.Errorf("unexpected engine operation")
			})
			if err != nil || calls != 0 || string(result) != `{"mode":"review"}` {
				t.Fatalf("entry module registration: %s err=%v calls=%d diagnostic=%s", result, err, calls, &diagnostic)
			}
		})
	}
}

func TestDispatcherRuntimeCaptureEnvelope(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, control := range []string{"path metadata", "escaped request", "oversized envelope"} {
		t.Run(control, func(t *testing.T) {
			root, d := dispatcherFixture(t)
			const largeData = (32 << 20) - (64 << 10)
			name, count, size := "host/bulk/data.bin", 1, largeData
			request, requestLength := json.RawMessage(`"`+strings.Repeat("<", dispatcherFrameLimit-2)+`"`), dispatcherFrameLimit-2
			if control == "path metadata" {
				name = "host/bulk/" + strings.Repeat(strings.Repeat("a", 200)+"/", 4)
				count = 4000
				size = largeData / count
				request, requestLength = json.RawMessage(`{}`), 0
			} else if control == "oversized envelope" {
				size, request, requestLength = 1, json.RawMessage(`{}`), 0
			}
			d.Skills[0].HostDispatcher.Dependencies = append(d.Skills[0].HostDispatcher.Dependencies, "host/bulk")
			first := name
			for i := 0; i < count; i++ {
				file := name
				if count > 1 {
					file = path.Join(name, fmt.Sprintf("data-%04d-\u2028.bin", i))
				}
				if i == 0 {
					first = file
				}
				put(t, root, file, strings.Repeat("x", size))
			}
			quoted, _ := json.Marshal(first)
			body := fmt.Sprintf("def dispatch(context, engine):\n    return {'bytes':len(engine.read_asset(%s)), 'request':len(context['request'])}\n", quoted)
			if control == "oversized envelope" {
				body = "def dispatch(context, engine):\n    return engine.start(intent={})\n"
			}
			put(t, root, "host/main.py", body)
			writeDispatcherDescriptor(t, root, d)
			p, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := p.DispatcherManifest("demo")
			if err != nil {
				t.Fatal(err)
			}
			payload, err := p.dispatcherPayload("demo", *manifest, request)
			if err != nil || control != "oversized envelope" && len(payload) <= 48<<20 {
				t.Fatalf("capture did not exercise the former envelope cutoff: %d %v", len(payload), err)
			}
			timeout := 20 * time.Second
			if control == "path metadata" {
				// This control serializes 32 MiB and 4,000 long paths twice.
				// Allow slow race-instrumented hosts to complete the valid envelope.
				timeout = time.Minute
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			var diagnostic bytes.Buffer
			if control == "oversized envelope" {
				cmd := exec.CommandContext(ctx, python, "-I", "-S", "-B", "-c", dispatcherRunner, strconv.Itoa(len(payload)-1))
				cleanup, err := process.Supervise(cmd)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanup()
				cmd.WaitDelay = 3 * time.Second
				cmd.Stdin, cmd.Stderr = bytes.NewReader(append(payload, '\n')), &diagnostic
				output, err := cmd.Output()
				if err == nil || len(output) != 0 || !strings.Contains(diagnostic.String(), "invalid dispatcher capture envelope") {
					t.Fatalf("oversized envelope reached host/protocol effects: %q %v %s", output, err, &diagnostic)
				}
				return
			}
			calls := 0
			result, err := p.runDispatcher(ctx, python, "demo", *manifest, request, &diagnostic, func(context.Context, dispatcherCall) (json.RawMessage, error) {
				calls++
				return nil, fmt.Errorf("unexpected engine operation")
			})
			want := fmt.Sprintf(`{"bytes":%d,"request":%d}`, size, requestLength)
			if err != nil || calls != 0 || string(result) != want {
				t.Fatalf("valid expanded envelope: %s want %s calls=%d err=%v diagnostic=%s", result, want, calls, err, &diagnostic)
			}
		})
	}
}
