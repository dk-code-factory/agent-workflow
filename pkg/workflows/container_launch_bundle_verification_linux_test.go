package workflows

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"golang.org/x/sys/unix"
)

// Observe real verifier IO without replacing the verifier or adding a production
// hook. Alternating open/close events keep repeated opens from coalescing.
type bundleReadWatch struct {
	fd    int
	names map[int]string
}

func watchBundleReads(t *testing.T, names ...string) *bundleReadWatch {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	w := &bundleReadWatch{fd: fd, names: map[int]string{}}
	t.Cleanup(func() { _ = unix.Close(fd) })
	for _, name := range names {
		wd, err := unix.InotifyAddWatch(fd, name, unix.IN_OPEN|unix.IN_CLOSE_NOWRITE)
		if err != nil {
			t.Fatal(err)
		}
		w.names[wd] = name
	}
	return w
}

func (w *bundleReadWatch) opens(t *testing.T) map[string]int {
	t.Helper()
	counts, closed := map[string]int{}, map[string]int{}
	buffer := make([]byte, 64<<10)
	for {
		n, err := unix.Read(w.fd, buffer)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if err != nil || n == 0 {
			t.Fatalf("inotify read=%d: %v", n, err)
		}
		for offset := 0; offset < n; {
			if n-offset < unix.SizeofInotifyEvent {
				t.Fatal("truncated inotify header")
			}
			header := buffer[offset:]
			wd := int(int32(binary.NativeEndian.Uint32(header)))
			mask := binary.NativeEndian.Uint32(header[4:])
			length := int(binary.NativeEndian.Uint32(header[12:]))
			if offset+unix.SizeofInotifyEvent+length > n || mask&unix.IN_Q_OVERFLOW != 0 {
				t.Fatal("incomplete or overflowing inotify evidence")
			}
			name, ok := w.names[wd]
			if !ok || mask & ^uint32(unix.IN_OPEN|unix.IN_CLOSE_NOWRITE) != 0 {
				t.Fatalf("unexpected inotify event wd=%d mask=%x", wd, mask)
			}
			if mask&unix.IN_OPEN != 0 {
				counts[name]++
			}
			if mask&unix.IN_CLOSE_NOWRITE != 0 {
				closed[name]++
			}
			offset += unix.SizeofInotifyEvent + length
		}
	}
	for _, name := range w.names {
		if counts[name] != closed[name] {
			t.Fatalf("unclosed watched reads: %s opens=%d closes=%d", name, counts[name], closed[name])
		}
	}
	return counts
}

type launchBundleFixture struct {
	e        *Executor
	store    *SQLiteStore
	d        *workflowDocker
	protocol *protocolFixture
	ctx      context.Context
	p        *ContainerImplementation
	step     Step
	action   ActionContext
	paths    []string
}

func newLaunchBundleFixture(t *testing.T) *launchBundleFixture {
	t.Helper()
	e, store, d := containerExecutor(t)
	e.Slots = make(chan struct{}, 2)
	e.Capacity = &Capacity{Slots: e.Slots}
	e.MaxParallel = 2
	putHelper(t, e.WorkspaceDir, "workflows/helpers/one.txt", "first retained helper", 0644)
	putHelper(t, e.WorkspaceDir, "workflows/helpers/two.txt", "second retained helper", 0644)
	f := &protocolFixture{binding: "fixed"}
	source := strings.Replace(structuredWorkflow, "container: ubuntu:24.04", "container: {image: ubuntu:24.04, files: [helpers/]}", 1)
	source = strings.Replace(source, "effect: read_only", "effect: read_only\n        revalidation: {version: 1, input-field: value, values: [ready, alternate]}", 1)
	installProtocolWorkflow(t, e, d, f, source)
	run, err := e.Prepare(t.Context(), RunRequest{Ref: "workflows/test.yml", TaskGroup: "bundle-verification"})
	if err != nil {
		t.Fatal(err)
	}
	_, snapshot, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.bundleOrigin, e.CommandExecution, e.packageBinding = run.ID, snapshot.Execution, snapshot.Package
	if err = e.configureActions(snapshot.Definitions); err != nil {
		t.Fatal(err)
	}
	run.Status = RunStatusRunning
	if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	job := snapshot.Definitions["workflows/test.yml"].Jobs["capture"]
	directory, err := store.bundleDirectory(job.Container.Implementation.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	return &launchBundleFixture{e: e, store: store, d: d, protocol: f, ctx: fenceContext(t.Context(), run), p: job.Container.Implementation, step: job.Steps[0],
		action: ActionContext{RunID: run.ID, Generation: run.Generation, JobID: "capture", StepID: "current", OperationKey: "fixed", AttemptID: randomID(), Attempt: 1},
		paths:  []string{filepath.Join(directory, "bundle.json"), filepath.Join(directory, "files/helpers/one.txt"), filepath.Join(directory, "files/helpers/two.txt")}}
}

func (f *launchBundleFixture) scope(t *testing.T, parent *ContainerImplementation) context.Context {
	t.Helper()
	scope := &jobContainerScope{implementation: parent, slots: f.e.Slots, executor: f.e}
	t.Cleanup(func() {
		if err := scope.close(f.ctx); err != nil {
			t.Error(err)
		}
	})
	return context.WithValue(f.ctx, jobContainerKey{}, scope)
}

func (f *launchBundleFixture) credit(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	bundle, release, parallel, err := f.e.reserveContainerRevalidation(ctx)
	if err != nil || !parallel {
		t.Fatalf("reserve paired capacity: parallel=%v err=%v", parallel, err)
	}
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	var descriptor *containerRevalidationDescriptor
	for _, action := range f.e.applicationActions {
		descriptor = action.revalidation
	}
	if descriptor == nil || descriptor.implementation != f.p {
		t.Fatal("missing admitted revalidation descriptor")
	}
	permit := &containerRevalidationPermit{descriptor: descriptor, action: f.action, parentBundle: bundle, setup: make(chan struct{}, 1), cancel: cancel}
	return context.WithValue(ctx, containerRevalidationKey{}, permit)
}

func (f *launchBundleFixture) hook(ctx context.Context, phase string) error {
	_, err := f.e.containerHook(ctx, f.step, f.p, f.action, phase, json.RawMessage(`{"value":"ready"}`), json.RawMessage(`{"resource":"fixed"}`), ActionValue{Output: json.RawMessage(`{"head":"ready"}`)})
	return err
}

func TestContainerHelperLaunchVerifiesSameBundleOnce(t *testing.T) {
	for _, mode := range []string{"scoped", "credit", "unscoped", "shared-exec", "equal-copy", "distinct", "nil-selected-bundle"} {
		t.Run(mode, func(t *testing.T) {
			f := newLaunchBundleFixture(t)
			ctx, phase, want := f.ctx, "bindings", 1
			paths := append([]string(nil), f.paths...)
			switch mode {
			case "scoped", "credit", "shared-exec":
				ctx = f.scope(t, f.p)
				if mode == "credit" {
					ctx = f.credit(t, ctx)
				}
				if mode == "shared-exec" {
					phase = "execute"
					if err := f.hook(ctx, phase); err != nil {
						t.Fatal(err)
					}
				}
			case "equal-copy":
				parent, bundle := *f.p, *f.p.Bundle
				parent.Bundle = &bundle
				ctx, want = f.scope(t, &parent), 2
			case "distinct":
				parent := *f.p
				base := t.TempDir()
				putHelper(t, base, "other.txt", "distinct parent", 0644)
				var err error
				parent.Bundle, err = f.store.CaptureHelperBundle(ctx, f.action.RunID, base, []string{"other.txt"})
				if err != nil {
					t.Fatal(err)
				}
				directory, err := f.store.bundleDirectory(parent.Bundle)
				if err != nil {
					t.Fatal(err)
				}
				paths = append(paths, filepath.Join(directory, "bundle.json"), filepath.Join(directory, "files/other.txt"))
				ctx = f.scope(t, &parent)
			case "nil-selected-bundle":
				ctx = f.scope(t, f.p)
				selected := *f.p
				selected.Bundle = nil
				f.p = &selected
			}
			watch := watchBundleReads(t, paths...)
			start := time.Now()
			if err := f.hook(ctx, phase); err != nil {
				t.Fatal(err)
			}
			elapsed := time.Since(start)
			counts := watch.opens(t)
			for _, name := range paths {
				if counts[name] != want {
					t.Errorf("full verification opens %s=%d; want %d", name, counts[name], want)
				}
			}
			t.Logf("SCRIPTED container API; real bundle verifier: phase=%s wall=%s opens=%v", phase, elapsed, counts)
		})
	}
}

func TestContainerHelperLaunchRechecksChangedBundle(t *testing.T) {
	for _, mode := range []string{"scoped", "credit", "shared-exec"} {
		for _, injury := range []string{"content", "manifest", "mode", "symlink", "extra"} {
			t.Run(mode+"/"+injury, func(t *testing.T) {
				f := newLaunchBundleFixture(t)
				ctx, phase := f.scope(t, f.p), "bindings"
				if mode == "credit" {
					ctx = f.credit(t, ctx)
				}
				if mode == "shared-exec" {
					phase = "execute"
				}
				if err := f.hook(ctx, phase); err != nil {
					t.Fatal(err)
				}
				file := f.paths[1]
				switch injury {
				case "content":
					info, err := os.Stat(file)
					if err != nil {
						t.Fatal(err)
					}
					if err = os.Chmod(file, 0644); err == nil {
						err = os.WriteFile(file, []byte(strings.Repeat("x", int(info.Size()))), 0644)
					}
					if err == nil {
						err = os.Chmod(file, info.Mode())
					}
					if err != nil {
						t.Fatal(err)
					}
				case "manifest":
					if err := os.Chmod(f.paths[0], 0644); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(f.paths[0], []byte("{}"), 0444); err != nil {
						t.Fatal(err)
					}
				case "mode":
					if err := os.Chmod(file, 0644); err != nil {
						t.Fatal(err)
					}
				case "symlink":
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(f.paths[2], file); err != nil {
						t.Fatal(err)
					}
				case "extra":
					if err := os.WriteFile(filepath.Join(filepath.Dir(file), "extra.txt"), []byte("undeclared"), 0444); err != nil {
						t.Fatal(err)
					}
				}
				f.protocol.mu.Lock()
				before := len(f.protocol.calls)
				f.protocol.mu.Unlock()
				if phase != "execute" {
					phase = "validate_checkpoint"
				}
				if err := f.hook(ctx, phase); err == nil || !strings.Contains(err.Error(), "retained helper") {
					t.Fatalf("changed current bundle was not rejected: %v", err)
				}
				f.protocol.mu.Lock()
				after := len(f.protocol.calls)
				f.protocol.mu.Unlock()
				if after != before {
					t.Fatal("helper ran after current bundle drift")
				}
			})
		}
	}
	for _, mode := range []string{"distinct-parent", "nil-selected-bundle", "nil-selected-implementation"} {
		t.Run(mode, func(t *testing.T) {
			f := newLaunchBundleFixture(t)
			parent := *f.p
			base := t.TempDir()
			putHelper(t, base, "parent.txt", "separate parent", 0644)
			var err error
			parent.Bundle, err = f.store.CaptureHelperBundle(f.ctx, f.action.RunID, base, []string{"parent.txt"})
			if err != nil {
				t.Fatal(err)
			}
			directory, err := f.store.bundleDirectory(parent.Bundle)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Chmod(filepath.Join(directory, "files/parent.txt"), 0644); err != nil {
				t.Fatal(err)
			}
			ctx := f.scope(t, &parent)
			switch mode {
			case "nil-selected-bundle":
				selected := *f.p
				selected.Bundle = nil
				f.p = &selected
			case "nil-selected-implementation":
				step := f.step
				step.Uses, step.ContainerImplementation = "docker://"+f.p.Image.ID, nil
				ctx = invocationContext(ctx, f.store, &Attempt{ID: "missing-implementation"})
				_, _, err = f.e.runContainerIO(ctx, step, []string{"helper"}, nil, containerapi.Streams{}, f.e.Slots)
			}
			if mode != "nil-selected-implementation" {
				err = f.hook(ctx, "bindings")
			}
			if err == nil || !strings.Contains(err.Error(), "retained helper") {
				t.Fatalf("corrupt parent bundle not rejected: %v", err)
			}
			f.protocol.mu.Lock()
			calls := len(f.protocol.calls)
			f.protocol.mu.Unlock()
			if calls != 0 {
				t.Fatal("helper ran after distinct parent bundle drift")
			}
		})
	}
}
