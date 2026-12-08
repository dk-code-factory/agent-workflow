//go:build linux

package containerapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This is a SCRIPTED runtime, not Podman/store or namespace qualification. It
// executes the genuine fixed self-probe and records the exact supplied argv.
func identityFake(t *testing.T, behavior string) (*podmanRuntime, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	root, _ := json.Marshal(dir)
	mode, _ := json.Marshal(behavior)
	script := `#!` + python + `
import json,os,pathlib,select,socket,subprocess,sys,time
root=pathlib.Path(` + string(root) + `)
mode=` + string(mode) + `
args=sys.argv[1:]
with (root/'calls').open('a') as f: f.write(json.dumps({'args':args,'env':dict(os.environ)})+'\n')
if args[0]=='info':
 if mode=='diagnostic-error': sys.exit(125)
 host=os.uname().nodename if mode=='oracle' else 'fallback'
 graph=str(root/'store') if mode=='oracle' else str(root)
 if (root/'selected-root').exists(): graph=(root/'selected-root').read_text()
 print(json.dumps({'host':{'hostname':host},'store':{'graphRoot':graph}}));sys.exit(0)
assert args[:2]==['unshare','--'] and len(args)==4
(root/'group').write_text(str(os.getpgrp()))
if mode=='unsupported': sys.exit(125)
if mode=='malformed': print('{"version":1,"version":1}');sys.exit(0)
if mode=='wrong-exe':
 source="import json,os,pathlib,time;raw=pathlib.Path('/proc/self/stat').read_text();birth=int(raw[raw.rfind(')')+1:].split()[19]);print(json.dumps({'version':1,'kind':'opening','pid':os.getpid(),'birth':birth}),flush=True);time.sleep(10)"
 child=subprocess.Popen([sys.executable,'-c',source]);sys.exit(child.wait())
if mode=='no-ready':
 child=subprocess.Popen([sys.executable,'-c','import time;time.sleep(10)']);(root/'child').write_text(str(child.pid));child.wait();sys.exit(0)
env=dict(os.environ);env['CONTAINERS_GRAPHROOT']=str(root/'store/../store');env['CONTAINERS_RUNROOT']=str(root/'run')
if (root/'selected-root').exists(): env['CONTAINERS_GRAPHROOT']=(root/'selected-root').read_text()
if mode=='relative': env['CONTAINERS_GRAPHROOT']='relative'
if mode=='leader-exit':
 parent=os.getpid();child=os.fork()
 if child==0:
  while os.getppid()==parent: time.sleep(.001)
  os.execve(args[2],args[2:],env)
 (root/'child').write_text(str(child));os._exit(0)
if mode in ('result-held','trailing','source-gone'):
 parent_control,child_control=socket.socketpair()
 child=subprocess.Popen(args[2:],env=env,stderr=child_control,stdout=subprocess.PIPE)
 child_control.close();upstream=os.fdopen(os.dup(2),'rb',buffering=0)
 (root/'child').write_text(str(child.pid))
 sys.stdout.buffer.write(child.stdout.readline());sys.stdout.buffer.flush()
 parent_control.sendall(upstream.readline())
 sys.stdout.buffer.write(child.stdout.readline());sys.stdout.buffer.flush()
 parent_control.sendall(upstream.readline())
 result=child.stdout.readline()
 if mode=='result-held':
  (root/'result-held').write_text('yes');time.sleep(10)
 if mode=='source-gone':
  child.kill();child.wait();sys.stdout.buffer.write(result);sys.stdout.buffer.flush();time.sleep(10);sys.exit(0)
 sys.stdout.buffer.write(result+b'extra\n');sys.stdout.buffer.flush()
 parent_control.sendall(upstream.readline());parent_control.shutdown(socket.SHUT_WR)
 sys.exit(child.wait())
if mode in ('diagnostic-overflow','diagnostic-overflow-stall'):
 os.write(2,b'x'*65537)
 if mode=='diagnostic-overflow-stall':
  (root/'overflow-held').write_text('yes');time.sleep(10)
if mode=='diagnostic-bounded': os.write(2,b'x'*65536)
child=subprocess.Popen(args[2:],env=env)
(root/'child').write_text(str(child.pid))
sys.exit(child.wait())
`
	path := filepath.Join(dir, "podman")
	if err = os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	r, err := openPodman(Selection{Transport: PodmanCLI, Executable: path, Environment: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "TMPDIR=" + dir}})
	if err != nil {
		t.Fatal(err)
	}
	return r, dir
}

func identityCalls(t *testing.T, dir string) []struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
} {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	var result []struct {
		Args []string          `json:"args"`
		Env  map[string]string `json:"env"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Args []string          `json:"args"`
			Env  map[string]string `json:"env"`
		}
		if err = json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		result = append(result, row)
	}
	return result
}

func TestPodmanIdentityFreshFixedSelfProbe(t *testing.T) {
	r, dir := identityFake(t, "valid")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		identity, used, err := r.freshLocalProbeIdentity(ctx)
		if err != nil || !used {
			t.Fatal(identity, used, err)
		}
		var v struct {
			Host  struct{ Hostname string }
			Store struct{ GraphRoot string }
		}
		if json.Unmarshal([]byte(identity), &v) != nil || v.Host.Hostname != host || v.Store.GraphRoot != filepath.Join(dir, "store") {
			t.Fatal(identity)
		}
	}
	calls := identityCalls(t, dir)
	if len(calls) != 2 {
		t.Fatal("fresh probe not repeated", calls)
	}
	for _, call := range calls {
		if len(call.Args) != 4 || call.Args[0] != "unshare" || call.Args[1] != "--" || call.Args[3] != "__podman_identity_probe_v1" || call.Args[2] != "/proc/self/fd/0" {
			t.Fatal(call.Args)
		}
		for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "TMPDIR"} {
			if call.Env[key] != dir {
				t.Fatal("selection changed", key)
			}
		}
		if _, ok := call.Env["CONTAINERS_GRAPHROOT"]; ok {
			t.Fatal("caller supplied authority")
		}
	}
}

func TestPodmanIdentityOrdinaryUnsupportedAndMalformedFallback(t *testing.T) {
	for _, mode := range []string{"unsupported", "malformed", "relative"} {
		t.Run(mode, func(t *testing.T) {
			r, dir := identityFake(t, mode)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			_, used, err := r.freshLocalProbeIdentity(ctx)
			if used || err != nil {
				t.Fatal(used, err)
			}
			got, err := r.infoIdentity(ctx)
			if err != nil || !strings.Contains(got, "fallback") {
				t.Fatal(got, err)
			}
			calls := identityCalls(t, dir)
			if len(calls) != 2 || calls[0].Args[0] != "unshare" || calls[1].Args[0] != "info" {
				t.Fatal(calls)
			}
		})
	}
}

func TestPodmanIdentityAssociationRefusalNeverFallsBack(t *testing.T) {
	r, dir := identityFake(t, "wrong-exe")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, used, err := r.freshLocalProbeIdentity(ctx)
	if !used || err == nil {
		t.Fatal(used, err)
	}
	if len(identityCalls(t, dir)) != 1 {
		t.Fatal("association failure fell back")
	}
}

func TestPodmanIdentityNoReadyCancellationOwnsGroup(t *testing.T) {
	r, dir := identityFake(t, "no-ready")
	end, cancelEnd := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelEnd()
	ctx, cancel := context.WithCancel(end)
	done := make(chan error, 1)
	go func() { _, _, err := r.freshLocalProbeIdentity(ctx); done <- err }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
			break
		}
		select {
		case <-end.Done():
			t.Fatal("fake child not started")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-end.Done():
		t.Fatal("canceled identity did not join")
	}
	groupRaw, err := os.ReadFile(filepath.Join(dir, "group"))
	if err != nil {
		t.Fatal(err)
	}
	group, err := strconv.Atoi(string(groupRaw))
	if err != nil {
		t.Fatal(err)
	}
	if err = identityGroupStopped(group, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(identityCalls(t, dir)) != 1 {
		t.Fatal("cancellation renewed fallback")
	}
}

func TestPodmanIdentityUnsupportedSelectionDoesNotProbe(t *testing.T) {
	r, dir := identityFake(t, "valid")
	if _, used, err := r.probeIdentity(context.Background()); used || err != nil {
		t.Fatal(used, err)
	}
	r.selection.Endpoint = "unix:///not-selected-by-this-test"
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, used, err := r.probeIdentity(ctx); used || err != nil {
		t.Fatal(used, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("unsupported path executed", err)
	}
}

func TestPodmanIdentityPostReadyCancellationAndSourceLoss(t *testing.T) {
	for _, mode := range []string{"result-held", "source-gone", "leader-exit"} {
		t.Run(mode, func(t *testing.T) {
			r, dir := identityFake(t, mode)
			end, cancelEnd := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancelEnd()
			ctx, cancel := context.WithCancel(end)
			defer cancel()
			type result struct {
				used bool
				err  error
			}
			done := make(chan result, 1)
			go func() { _, used, err := r.freshLocalProbeIdentity(ctx); done <- result{used, err} }()
			if mode == "result-held" {
				for {
					if _, err := os.Stat(filepath.Join(dir, "result-held")); err == nil {
						break
					}
					select {
					case <-end.Done():
						t.Fatal("genuine probe result not held")
					default:
						time.Sleep(time.Millisecond)
					}
				}
				cancel()
			}
			select {
			case got := <-done:
				if !got.used || got.err == nil {
					t.Fatal(got)
				}
				if mode == "result-held" && !errors.Is(got.err, context.Canceled) {
					t.Fatal(got.err)
				}
			case <-end.Done():
				t.Fatal("probe source/lifetime injury did not join")
			}
			if len(identityCalls(t, dir)) != 1 {
				t.Fatal("source/lifetime failure fell back")
			}
			raw, err := os.ReadFile(filepath.Join(dir, "group"))
			if err != nil {
				t.Fatal(err)
			}
			group, err := strconv.Atoi(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			if err = identityGroupStopped(group, time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPodmanIdentityTrailingOutputCannotBecomeIdentity(t *testing.T) {
	r, dir := identityFake(t, "trailing")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, used, err := r.freshLocalProbeIdentity(ctx)
	if used || err != nil {
		t.Fatal(used, err)
	}
	got, err := r.infoIdentity(ctx)
	if err != nil || !strings.Contains(got, "fallback") {
		t.Fatal(got, err)
	}
	if len(identityCalls(t, dir)) != 2 {
		t.Fatal("original fallback not used once")
	}
}

func TestPodmanIdentityEndedCallerDoesNotStart(t *testing.T) {
	r, dir := identityFake(t, "valid")
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, used, err := r.freshLocalProbeIdentity(ctx)
	if !used || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(used, err)
	}
	if _, err = os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("ended caller started runtime", err)
	}
}

func TestPodmanIdentityExactOldEncodingAndExplicitDiagnosticDifference(t *testing.T) {
	for _, mode := range []string{"oracle", "diagnostic-error"} {
		t.Run(mode, func(t *testing.T) {
			r, _ := identityFake(t, mode)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			got, used, err := r.freshLocalProbeIdentity(ctx)
			if err != nil || !used {
				t.Fatal(got, used, err)
			}
			old, oldErr := r.infoIdentity(ctx)
			if mode == "oracle" && (oldErr != nil || old != got) {
				t.Fatal("original identity bytes changed", old, got, oldErr)
			}
			if mode == "diagnostic-error" && oldErr == nil {
				t.Fatal("fixture did not retain unrelated full-info failure")
			}
		})
	}
}

func TestPodmanIdentityChangedBetweenFreshInvocations(t *testing.T) {
	r, dir := identityFake(t, "oracle")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	environment := append([]string(nil), r.selection.Environment...)
	first, used, err := r.freshLocalProbeIdentity(ctx)
	if !used || err != nil {
		t.Fatal(first, used, err)
	}
	changed := filepath.Join(dir, "replacement-store")
	if err = os.WriteFile(filepath.Join(dir, "selected-root"), []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	second, used, err := r.freshLocalProbeIdentity(ctx)
	if !used || err != nil || second == first || !strings.Contains(second, changed) {
		t.Fatal(first, second, used, err)
	}
	if err = CheckSelection(ctx, r, Selection{Identity: first}); err == nil {
		t.Fatal("changed current store accepted")
	}
	if !reflect.DeepEqual(environment, r.selection.Environment) {
		t.Fatal("retained environment mutated")
	}
	if len(identityCalls(t, dir)) != 3 {
		t.Fatal("authority observation skipped or cached")
	}
}

func TestPodmanIdentityConcurrentOwnersRemainIndependent(t *testing.T) {
	r, dir := identityFake(t, "valid")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type outcome struct {
		value string
		used  bool
		err   error
	}
	done := make(chan outcome, 2)
	for range 2 {
		go func() { value, used, err := r.freshLocalProbeIdentity(ctx); done <- outcome{value, used, err} }()
	}
	first := <-done
	second := <-done
	if first.err != nil || second.err != nil || !first.used || !second.used || first.value != second.value {
		t.Fatal(first, second)
	}
	if len(identityCalls(t, dir)) != 2 {
		t.Fatal("concurrent proof reused another result")
	}
}

func TestPodmanIdentityBoundedDiagnosticChannel(t *testing.T) {
	for _, mode := range []string{"diagnostic-bounded", "diagnostic-overflow"} {
		t.Run(mode, func(t *testing.T) {
			r, dir := identityFake(t, mode)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			value, used, err := r.freshLocalProbeIdentity(ctx)
			if mode == "diagnostic-bounded" {
				if value == "" || !used || err != nil {
					t.Fatal(value, used, err)
				}
			} else if value != "" || !used || err == nil || !strings.Contains(err.Error(), "diagnostics exceeded bound") {
				t.Fatal(value, used, err)
			}
			if len(identityCalls(t, dir)) != 1 {
				t.Fatal("diagnostic error renewed authority observation")
			}
		})
	}
}

func TestPodmanIdentityDiagnosticFailureInterruptsStalledFrame(t *testing.T) {
	r, dir := identityFake(t, "diagnostic-overflow-stall")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		value, used, err := r.freshLocalProbeIdentity(ctx)
		if value != "" || !used || err == nil {
			done <- fmt.Errorf("overflow became fallback or success: %q %v %v", value, used, err)
			return
		}
		done <- err
	}()
	// This is a failure-response bound inside the unchanged 15s caller end;
	// the fake keeps stdout open for 10s and cannot complete a frame.
	select {
	case err := <-done:
		if !strings.Contains(err.Error(), "diagnostics exceeded bound") {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("diagnostic overflow was not observed during the frame wait")
	}
	if ctx.Err() != nil || len(identityCalls(t, dir)) != 1 {
		t.Fatal("failure needed a renewed authority call or caller expiration", ctx.Err())
	}
}

func TestPodmanIdentityHalfClosePreservesDiagnosticEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	end, _ := ctx.Deadline()
	control, child, err := identityControlSocket(end)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	defer child.Close()
	done := make(chan error, 1)
	go func() { done <- identityDrainDiagnostics(control) }()
	if err = control.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	var raw [1]byte
	if n, err := child.Read(raw[:]); n != 0 || err != io.EOF {
		t.Fatal("child lifetime did not receive EOF", n, err)
	}
	if _, err = child.Write([]byte("last diagnostic after authorization EOF")); err != nil {
		t.Fatal("half-close destroyed diagnostic direction", err)
	}
	if err = child.Close(); err != nil {
		t.Fatal(err)
	}
	if err = identityJoinDiagnostics(ctx, done, control, false); err != nil {
		t.Fatal(err)
	}
}

type identityErrorReader struct{ err error }

func (r identityErrorReader) Read([]byte) (int, error) { return 0, r.err }

func TestPodmanIdentityDiagnosticFailureCannotBecomeSuccess(t *testing.T) {
	want := errors.New("injected diagnostic read failure")
	if err := identityDrainDiagnostics(identityErrorReader{want}); !errors.Is(err, want) {
		t.Fatal(err)
	}
	for _, interrupted := range []bool{false, true} {
		done := make(chan error, 1)
		done <- want
		if err := identityJoinDiagnostics(t.Context(), done, io.NopCloser(strings.NewReader("")), interrupted); !errors.Is(err, want) {
			t.Fatal("genuine read failure hidden", interrupted, err)
		}
		done <- net.ErrClosed
		err := identityJoinDiagnostics(t.Context(), done, io.NopCloser(strings.NewReader("")), interrupted)
		if (err == nil) != interrupted {
			t.Fatal("local close classification changed", interrupted, err)
		}
	}
}

func TestPodmanIdentityBlockedExitRetainsSignalFreeReaper(t *testing.T) {
	// A blocked exit observer is deterministic; no uninterruptible host task
	// is needed. Its direct child remains owned and is eventually reaped.
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err, observed := identityObserveExit(ctx, exited)
	if observed || !errors.Is(err, context.Canceled) {
		t.Fatal("blocked observation passed original end", observed, err)
	}
	if err = identityReapCommand(cmd, exited, observed, err); err == nil {
		t.Fatal("outstanding reap reported as complete")
	}
	// Only the owned observer's completion enables the background Wait.
	exited <- nil
	end := time.Now().Add(15 * time.Second)
	for {
		_, err = os.Stat("/proc/" + strconv.Itoa(cmd.Process.Pid))
		if os.IsNotExist(err) {
			break
		}
		if !time.Now().Before(end) {
			t.Fatal("retained child was not eventually reaped", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPodmanIdentityExitObservationErrorIsNotExitProof(t *testing.T) {
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	want := errors.New("injected WNOWAIT error")
	exited <- want
	err, observed := identityObserveExit(t.Context(), exited)
	if !observed || !errors.Is(err, want) {
		t.Fatal(observed, err)
	}
	if err = identityReapCommand(cmd, exited, observed, err); err == nil {
		t.Fatal("failed exit observation reported as joined")
	}
	end := time.Now().Add(15 * time.Second)
	for {
		if _, err = os.Stat("/proc/" + strconv.Itoa(cmd.Process.Pid)); os.IsNotExist(err) {
			break
		}
		if !time.Now().Before(end) {
			t.Fatal("signal-free reaper did not join its owned child", err)
		}
		time.Sleep(time.Millisecond)
	}
}
