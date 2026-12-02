//go:build linux

package workflows

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type nativeResumeLog struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (l *nativeResumeLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.Write(p)
}

func (l *nativeResumeLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

// Closing done publishes the single Wait result to every readiness/cleanup
// observer. Observing an early exit cannot consume cleanup's completion.
type nativeResumeChild struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func nativeResumeStartChild(cmd *exec.Cmd) (*nativeResumeChild, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &nativeResumeChild{cmd: cmd, done: make(chan struct{})}
	go func() { child.err = cmd.Wait(); close(child.done) }()
	return child, nil
}

func (p *nativeResumeChild) wait(limit time.Duration) (bool, error) {
	select {
	case <-p.done:
		return true, p.err
	default:
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-p.done:
		return true, p.err
	case <-timer.C:
		return false, nil
	}
}

func (p *nativeResumeChild) awaitReady(ready func() bool, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		if finished, err := p.wait(0); finished {
			return fmt.Errorf("controller exited before readiness: %v", err)
		}
		if ready() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("controller readiness deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p *nativeResumeChild) stop(shutdown func() error, grace, killWait time.Duration) error {
	if finished, err := p.wait(0); finished {
		return err
	}
	shutdownErr := shutdown()
	if finished, err := p.wait(grace); finished {
		return errors.Join(shutdownErr, err)
	}
	killErr := p.cmd.Process.Kill()
	finished, waitErr := p.wait(killWait)
	if !finished {
		waitErr = fmt.Errorf("controller did not join after kill")
	}
	return errors.Join(shutdownErr, fmt.Errorf("controller join deadline"), killErr, waitErr)
}

// The launcher must be joined before discover/stop: stock Start has then either
// exec'd its detached controller or failed, and no later controller can appear.
// Full argv and a test-unique executable/workspace establish ownership before
// socket publication. A live pidfd check after validation excludes PID reuse.
type nativeResumeDaemonOwner struct {
	binary string
	argv   []string
	pidfds map[int]int
}

func (o *nativeResumeDaemonOwner) registerCleanup(register func(func()), shutdown func() error, report func(error), grace, killWait time.Duration) {
	register(func() {
		if err := o.stop(shutdown, grace, killWait); err != nil {
			report(err)
		}
	})
}

func nativeResumePollPIDFD(fd int, limit time.Duration) (bool, error) {
	deadline := time.Now().Add(limit)
	for {
		remaining := max(time.Until(deadline), 0)
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(poll, int((remaining+time.Millisecond-1)/time.Millisecond))
		if errors.Is(err, unix.EINTR) && time.Now().Before(deadline) {
			continue
		}
		return n == 1, err
	}
}

func (o *nativeResumeDaemonOwner) discover() error {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	if o.pidfds == nil {
		o.pidfds = map[int]int{}
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || !entry.IsDir() {
			continue
		}
		if _, known := o.pidfds[pid]; known {
			continue
		}
		proc := filepath.Join("/proc", entry.Name())
		// This prefilter grants no authority; repeat it after opening the pidfd.
		if executable, err := os.Readlink(filepath.Join(proc, "exe")); err != nil || executable != o.binary {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			return err
		}
		executable, exeErr := os.Readlink(filepath.Join(proc, "exe"))
		command, argvErr := os.ReadFile(filepath.Join(proc, "cmdline"))
		parts := strings.Split(string(command), "\x00")
		if len(parts) > 0 && parts[len(parts)-1] == "" {
			parts = parts[:len(parts)-1]
		}
		exited, pollErr := nativeResumePollPIDFD(fd, 0)
		if exeErr != nil || argvErr != nil || executable != o.binary || !slices.Equal(parts, o.argv) || pollErr != nil || exited {
			unix.Close(fd)
			continue
		}
		o.pidfds[pid] = fd
	}
	return nil
}

func (o *nativeResumeDaemonOwner) stop(shutdown func() error, grace, killWait time.Duration) error {
	discoverErr := o.discover()
	if len(o.pidfds) == 0 {
		return discoverErr
	}
	shutdownErr := shutdown()
	var lifecycleErr error
	for pid, fd := range o.pidfds {
		if exited, err := nativeResumePollPIDFD(fd, grace); err != nil || !exited {
			killErr := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
			exited, waitErr := nativeResumePollPIDFD(fd, killWait)
			if !exited {
				waitErr = errors.Join(waitErr, fmt.Errorf("owned controller did not exit after kill"))
			}
			lifecycleErr = errors.Join(lifecycleErr, fmt.Errorf("owned controller join deadline"), err, killErr, waitErr)
		}
		unix.Close(fd)
		delete(o.pidfds, pid)
	}
	return errors.Join(discoverErr, shutdownErr, lifecycleErr)
}

func TestNativeResumeLifecycleEarlyExit(t *testing.T) {
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	cmd := exec.Command(os.Args[0], "-test.run=^TestNativeResumeLifecycleProcess$")
	cmd.Env = append(os.Environ(), "AW_NATIVE_RESUME_PROCESS=exit")
	child, err := nativeResumeStartChild(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.stop(func() error { return nil }, time.Second, time.Second) })
	if err := child.awaitReady(func() bool { return false }, 5*time.Second); err == nil || !strings.Contains(err.Error(), "exited before readiness") {
		t.Fatalf("early exit accepted: %v", err)
	}
	// Readiness has already observed completion. Repeated cleanup must read the
	// same result immediately, without waiting for a nonexistent second Wait.
	for range 2 {
		start := time.Now()
		err := child.stop(func() error { t.Error("shutdown called after exit"); return nil }, time.Second, time.Second)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 23 || time.Since(start) > time.Second {
			t.Fatalf("early-exit cleanup: %v", err)
		}
	}
}

func TestNativeResumeLifecycleBeforeSocketPublication(t *testing.T) {
	// Re-exec keeps race checking but removes its artificial per-child exit wait.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	for _, publication := range []string{"delayed", "missing"} {
		t.Run(publication, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "fixture-controller")
			original, err := os.ReadFile(os.Args[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary, original, 0755); err != nil {
				t.Fatal(err)
			}
			workspace := filepath.Join(root, "workspace")
			if err := os.Mkdir(workspace, 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{"-test.run=^TestNativeResumeLifecycleProcess$", "--", "controller", "--workspace", workspace, "--parallel", "4"}
			owner := &nativeResumeDaemonOwner{binary: binary, argv: append([]string{binary}, args...)}
			t.Cleanup(func() {
				if err := owner.stop(func() error { return nil }, time.Second, time.Second); err != nil {
					t.Error(err)
				}
			})
			cleanChild := func(child *nativeResumeChild, marker string) {
				t.Cleanup(func() {
					if finished, _ := child.wait(0); finished {
						return
					}
					if err := child.stop(func() error { return os.WriteFile(marker+".stop", nil, 0600) }, time.Second, time.Second); err != nil {
						t.Error(err)
					}
				})
			}
			launch := func(executable string, argv []string, marker string) *nativeResumeChild {
				t.Helper()
				cmd := exec.Command(executable, argv...)
				cmd.Env = append(os.Environ(), "AW_NATIVE_RESUME_PROCESS="+publication, "AW_NATIVE_RESUME_MARKER="+marker)
				child, err := nativeResumeStartChild(cmd)
				if err != nil {
					t.Fatal(err)
				}
				cleanChild(child, marker)
				if err := child.awaitReady(func() bool { _, err := os.Stat(marker + ".ready"); return err == nil }, 5*time.Second); err != nil {
					t.Fatal(err)
				}
				return child
			}
			owned := launch(binary, args, filepath.Join(root, "owned"))
			decoyArgs := slices.Clone(args)
			decoyArgs[4] = workspace + "-other"
			decoy := launch(binary, decoyArgs, filepath.Join(root, "decoy"))
			// Even identical claimed argv cannot authorize a different executable.
			otherBinary := filepath.Join(root, "other-controller")
			if err := os.WriteFile(otherBinary, original, 0755); err != nil {
				t.Fatal(err)
			}
			otherCmd := exec.Command(otherBinary, args...)
			otherCmd.Args[0] = binary
			otherCmd.Env = append(os.Environ(), "AW_NATIVE_RESUME_PROCESS=missing", "AW_NATIVE_RESUME_MARKER="+filepath.Join(root, "other"))
			other, err := nativeResumeStartChild(otherCmd)
			if err != nil {
				t.Fatal(err)
			}
			cleanChild(other, filepath.Join(root, "other"))
			if err := other.awaitReady(func() bool { _, err := os.Stat(filepath.Join(root, "other.ready")); return err == nil }, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, "owned.address")); !os.IsNotExist(err) {
				t.Fatalf("address published before ownership: %v", err)
			}
			if err := owner.discover(); err != nil || len(owner.pidfds) != 1 {
				t.Fatalf("pre-socket ownership: %d %v", len(owner.pidfds), err)
			}
			start := time.Now()
			err = owner.stop(func() error {
				if publication == "delayed" {
					if err := os.WriteFile(filepath.Join(root, "owned.publish"), nil, 0600); err != nil {
						return err
					}
					if err := owned.awaitReady(func() bool { _, err := os.Stat(filepath.Join(root, "owned.address")); return err == nil }, time.Second); err != nil {
						return err
					}
				}
				return fmt.Errorf("fixture shutdown unavailable")
			}, 50*time.Millisecond, time.Second)
			if err == nil || !strings.Contains(err.Error(), "join deadline") || time.Since(start) > 3*time.Second {
				t.Fatalf("bounded pre-socket cleanup: %v", err)
			}
			if finished, _ := owned.wait(time.Second); !finished {
				t.Fatal("owned daemon leaked")
			}
			if finished, _ := decoy.wait(0); finished {
				t.Fatal("different workspace daemon was stopped")
			}
			if finished, _ := other.wait(0); finished {
				t.Fatal("different executable daemon was stopped")
			}
		})
	}
}

func TestNativeResumeLifecycleNegativeAssertionCleanup(t *testing.T) {
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	root := t.TempDir()
	binary := filepath.Join(root, "fixture-controller")
	original, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, original, 0755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "negative-admission")
	args := []string{"-test.run=^TestNativeResumeLifecycleProcess$", "--", "controller", "--workspace", root, "--parallel", "4"}
	owner := &nativeResumeDaemonOwner{binary: binary, argv: append([]string{binary}, args...)}
	var registered func()
	var cleanupErr error
	var child *nativeResumeChild
	t.Cleanup(func() {
		if registered != nil {
			registered()
		}
		if child != nil {
			if finished, _ := child.wait(0); !finished {
				_ = child.stop(func() error { return os.WriteFile(marker+".stop", nil, 0600) }, time.Second, time.Second)
			}
		}
	})
	unexpectedAdmission := errors.New("negative resume unexpectedly admitted")
	negativeCase := func() error {
		owner.registerCleanup(func(cleanup func()) { registered = cleanup },
			func() error { return os.WriteFile(marker+".stop", nil, 0600) },
			func(err error) { cleanupErr = err }, time.Second, time.Second)
		cmd := exec.Command(binary, args...)
		cmd.Env = append(os.Environ(), "AW_NATIVE_RESUME_PROCESS=missing", "AW_NATIVE_RESUME_MARKER="+marker)
		var err error
		child, err = nativeResumeStartChild(cmd)
		if err != nil {
			return err
		}
		if err := child.awaitReady(func() bool { _, err := os.Stat(marker + ".ready"); return err == nil }, 5*time.Second); err != nil {
			return err
		}
		// Model an unexpectedly admitted negative CLI case returning at its first
		// assertion. Later positive-case setup is deliberately never reached.
		return unexpectedAdmission
	}
	if err := negativeCase(); !errors.Is(err, unexpectedAdmission) {
		t.Fatalf("negative-case fixture: %v", err)
	}
	if registered == nil {
		t.Fatal("negative assertion has no registered cleanup")
	}
	if _, err := os.Stat(marker + ".address"); !os.IsNotExist(err) {
		t.Fatalf("unexpected address publication: %v", err)
	}
	start := time.Now()
	registered()
	if cleanupErr != nil || time.Since(start) > 3*time.Second {
		t.Fatalf("negative-assertion cleanup: %v", cleanupErr)
	}
	if finished, err := child.wait(time.Second); !finished || err != nil {
		t.Fatalf("negative admission daemon not joined: %v", err)
	}
	if len(owner.pidfds) != 0 {
		t.Fatal("negative admission pidfd not closed")
	}
}

func TestNativeResumeLifecycleProcess(t *testing.T) {
	mode := os.Getenv("AW_NATIVE_RESUME_PROCESS")
	if mode == "" {
		return
	}
	if mode == "exit" {
		os.Exit(23)
	}
	marker := os.Getenv("AW_NATIVE_RESUME_MARKER")
	if marker == "" {
		os.Exit(24)
	}
	if err := os.WriteFile(marker+".ready", nil, 0600); err != nil {
		os.Exit(25)
	}
	for {
		if _, err := os.Stat(marker + ".stop"); err == nil {
			os.Exit(0)
		}
		if mode == "delayed" {
			if _, err := os.Stat(marker + ".publish"); err == nil {
				if err := os.WriteFile(marker+".address", []byte("fixture-address"), 0600); err != nil {
					os.Exit(26)
				}
				mode = "missing"
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}
