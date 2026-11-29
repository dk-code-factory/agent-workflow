package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDispatcherRuntimeRetainedIsolatedClosure(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("deterministic dispatcher controls require Python 3.11+", err)
	}
	root, _ := dispatcherFixture(t)
	put(t, root, "host/main.py", `import json, sys
from lib.helper import stage
def dispatch(context, engine):
    print("developer diagnostic")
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
	if !strings.Contains(diagnostic.String(), "developer diagnostic") {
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
				quoted, _ := json.Marshal(frame + "\n")
				body = fmt.Sprintf("import os\ndef dispatch(context, engine):\n    os.write(1, %s.encode())\n", quoted)
			case "no completion":
				body = "import os\ndef dispatch(context, engine):\n    os._exit(0)\n"
			case "interrupted":
				body = "import time\ndef dispatch(context, engine):\n    time.sleep(30)\n"
			}
			put(t, root, "host/main.py", body)
			p, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			manifest, _ := p.DispatcherManifest("demo")
			calls := 0
			var diagnostic bytes.Buffer
			timeout := 5 * time.Second
			if control == "interrupted" {
				timeout = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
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
				return json.RawMessage(`{"run_id":"retained"}`), nil
			})
			if control == "lookup" {
				if err != nil || calls != 1 || string(result) != `{"run_id":"retained"}` {
					t.Fatalf("lookup: %s %v calls=%d diagnostic=%s", result, err, calls, &diagnostic)
				}
			} else {
				wantCalls := 0
				if control == "uncertain start" || control == "oversized response" {
					wantCalls = 1
				}
				if err == nil || calls != wantCalls {
					t.Fatalf("protocol rejection/no retry: err=%v calls=%d diagnostic=%s", err, calls, &diagnostic)
				}
			}
		})
	}
}
