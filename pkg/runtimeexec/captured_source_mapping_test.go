package runtimeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

// Only the local Podman command protocol is SCRIPTED. LaunchContainer, its
// created invocation/owner, candidate and held source are actual. No namespace,
// workload, kernel mapping or read-only mount credit is claimed.
func mappingSession(t *testing.T) (context.Context, *ContainerSession, LaunchOptions) {
	t.Helper()
	original, source := capturedSourceFixture(t)
	ctx, cancel := context.WithTimeout(original, 15*time.Second)
	t.Cleanup(cancel)
	root := t.TempDir()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(root)
	script := filepath.Join(root, "podman")
	body := `#!` + python + `
import json,pathlib,sys
root=pathlib.Path(` + string(encoded) + `);a=sys.argv[1:];p=root/'object.json'
if a[0]=='info': print(json.dumps({'host':{'hostname':'mapping-fixture'},'store':{'graphRoot':str(root)}}))
elif a[:2]==['image','inspect']: print(json.dumps([{'Id':'a'*64,'Os':'linux','Architecture':'amd64','Config':{}}]))
elif a[0]=='create':
 labels=dict(a[i+1].split('=',1) for i,v in enumerate(a) if v=='--label');p.write_text(json.dumps({'Id':'b'*64,'Name':a[a.index('--name')+1],'Config':{'Labels':labels},'State':{'Running':False}}));print('b'*64)
elif a[:2]==['container','inspect']:
 if p.exists(): print('['+p.read_text()+']')
 else: sys.exit(125)
elif a[0]=='ps':
 if p.exists():
  v=json.loads(p.read_text());print(v['Id']+' '+v['Name'])
elif a[0]=='rm': p.unlink(missing_ok=True)
else: sys.exit(125)
`
	if err = os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	sel := containerapi.Selection{Transport: containerapi.PodmanCLI, Executable: script, Environment: []string{"PATH=" + os.Getenv("PATH")}}
	r, err := containerapi.Open(sel)
	if err != nil {
		t.Fatal(err)
	}
	sel.Identity, err = r.Identity(ctx)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	o := LaunchOptions{Policy: Policy{Mode: "container", Image: "fixture", UID: &uid, GID: &gid}, Selection: sel, Image: containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}, Guardian: fixtureGuardian(t, "amd64"), Workspace: t.TempDir(), State: t.TempDir(), Root: t.TempDir(), Command: []string{"not-started"}, CapturedSource: source}
	s, err := LaunchContainer(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return ctx, s, o
}

func TestCapturedSourceMappingGenuineLaunchActivatesAndForbidsOverride(t *testing.T) {
	ctx, s, o := mappingSession(t)
	got, err := s.ReadCapturedSourceOwnerMapping(ctx, o.CapturedSource, o.Policy, o.Selection)
	if err != nil || got.UID != os.Getuid() || got.GID != os.Getgid() || got.Kind != "local-podman-keepid-engine-owner-v1" {
		t.Fatal(got, err)
	}
	if err = s.enterMappingExec(""); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Exec(ctx, containerapi.ExecRequest{User: fmt.Sprint(os.Getuid())}, containerapi.Streams{}); err == nil {
		t.Fatal("activated user override accepted")
	}
	again, err := s.ReadCapturedSourceOwnerMapping(ctx, o.CapturedSource, o.Policy, o.Selection)
	if err != nil || got != again {
		t.Fatal(again, err)
	}
}
func TestCapturedSourceMappingPriorFailedOverridePermanentlyRefusesV2(t *testing.T) {
	ctx, s, o := mappingSession(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	// Existing Exec still returns its original cancellation error. Entry history
	// remains conservative even when no runtime ExecCreate was reached.
	if _, err := s.Exec(canceled, containerapi.ExecRequest{User: "1234"}, containerapi.Streams{}); err == nil {
		t.Fatal("canceled override succeeded")
	}
	if _, err := s.ReadCapturedSourceOwnerMapping(ctx, o.CapturedSource, o.Policy, o.Selection); err == nil {
		t.Fatal("failed prior override blessed")
	}
	if err := s.enterMappingExec("another"); err != nil {
		t.Fatal("v1-only history changed legacy permission", err)
	}
}

type mappingBarrierRuntime struct {
	containerapi.Runtime
	entered, release chan struct{}
	once             sync.Once
}

func (r *mappingBarrierRuntime) Inspect(ctx context.Context, id string) (containerapi.Object, bool, error) {
	r.once.Do(func() {
		close(r.entered)
		select {
		case <-r.release:
		case <-ctx.Done():
		}
	})
	return r.Runtime.Inspect(ctx, id)
}
func TestCapturedSourceMappingOverrideRacingActivationCannotBeBlessed(t *testing.T) {
	ctx, s, o := mappingSession(t)
	r := &mappingBarrierRuntime{Runtime: s.Runtime, entered: make(chan struct{}), release: make(chan struct{})}
	s.Runtime = r
	done := make(chan error, 1)
	go func() {
		_, err := s.ReadCapturedSourceOwnerMapping(ctx, o.CapturedSource, o.Policy, o.Selection)
		done <- err
	}()
	<-r.entered
	if err := s.enterMappingExec("1234"); err != nil {
		t.Fatal(err)
	}
	close(r.release)
	if err := <-done; err == nil {
		t.Fatal("in-flight override blessed")
	}
	if s.sourceMappingActive {
		t.Fatal("tainted candidate activated")
	}
}
func TestCapturedSourceMappingActualOwnerTreeAndFreshGuards(t *testing.T) {
	for _, injury := range []string{"policy", "selection", "owner", "source", "close", "cancel", "tree"} {
		t.Run(injury, func(t *testing.T) {
			ctx, s, o := mappingSession(t)
			switch injury {
			case "policy":
				uid := os.Getuid() + 1
				o.Policy.UID = &uid
			case "selection":
				o.Selection.Endpoint = "unix:///foreign"
			case "owner":
				originalOwner := s.Owner
				defer func() { s.Owner = originalOwner }()
				s.Owner.ID = "foreign"
			case "source":
				_, o.CapturedSource = capturedSourceFixture(t)
			case "close":
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "tree":
				if err := os.Chmod(o.CapturedSource.path, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/etc/passwd", filepath.Join(o.CapturedSource.path, "foreign")); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(o.CapturedSource.path, 0555); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.ReadCapturedSourceOwnerMapping(ctx, o.CapturedSource, o.Policy, o.Selection); err == nil {
				t.Fatal("injured mapping accepted")
			}
		})
	}
}
func TestCapturedSourceMappingCandidateSubsetAndPlainSessionRefuse(t *testing.T) {
	ctx, s, o := mappingSession(t)
	q, err := BuildRequest(o, s.Owner, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, injury := range []string{"docker", "remote", "uid", "gid", "niluid", "nilgid", "user", "keepid", "source"} {
		t.Run(injury, func(t *testing.T) {
			bad := o
			request := q
			switch injury {
			case "docker":
				bad.Selection.Transport = containerapi.DockerSDK
			case "remote":
				bad.Selection.Endpoint = "remote"
			case "uid":
				n := os.Getuid() + 1
				bad.Policy.UID = &n
			case "gid":
				n := os.Getgid() + 1
				bad.Policy.GID = &n
			case "niluid":
				bad.Policy.UID = nil
			case "nilgid":
				bad.Policy.GID = nil
			case "user":
				request.User = "1234:1234"
			case "keepid":
				request.KeepID = false
			case "source":
				bad.CapturedSource = nil
			}
			if prepareCapturedSourceMapping(ctx, bad, request) != nil {
				t.Fatal("unsupported candidate minted")
			}
		})
	}
	plain := &ContainerSession{Runtime: s.Runtime, Owner: s.Owner, capturedSource: o.CapturedSource, capturedOwner: s.capturedOwner}
	if _, err := plain.ReadCapturedSourceOwnerMapping(ctx, o.CapturedSource, o.Policy, o.Selection); err == nil {
		t.Fatal("plain session minted seal")
	}
}

func TestCapturedSourceMappingConcurrentCloseInvalidatesRead(t *testing.T) {
	ctx, s, o := mappingSession(t)
	r := &mappingBarrierRuntime{Runtime: s.Runtime, entered: make(chan struct{}), release: make(chan struct{})}
	s.Runtime = r
	done := make(chan error, 1)
	go func() {
		_, err := s.ReadCapturedSourceOwnerMapping(ctx, o.CapturedSource, o.Policy, o.Selection)
		done <- err
	}()
	<-r.entered
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	// Close marks its private lifecycle under the same mutex before runtime I/O.
	for !s.sourceClosed.Load() {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
			runtime.Gosched()
		}
	}
	close(r.release)
	if err := <-done; err == nil {
		t.Fatal("closed candidate blessed")
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

func TestCapturedSourceMappingOwnerTreeRetainsOriginal4096EntryBound(t *testing.T) {
	ctx, source := capturedSourceFixture(t)
	if err := os.Chmod(source.path, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4096; i++ {
		if err := os.WriteFile(filepath.Join(source.path, fmt.Sprintf("member-%04d", i)), nil, 0444); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(source.path, 0555); err != nil {
		t.Fatal(err)
	}
	if err := source.checkMappingOwners(ctx, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal("original4096 excludes outerroot", err)
	}
	if err := os.Chmod(source.path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.path, "overflow"), nil, 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source.path, 0555); err != nil {
		t.Fatal(err)
	}
	if err := source.checkMappingOwners(ctx, os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("4097th member accepted")
	}
}
