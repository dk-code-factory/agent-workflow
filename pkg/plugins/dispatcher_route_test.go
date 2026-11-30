package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func builtDispatcher(t *testing.T, source string, targets []string) string {
	t.Helper()
	root, descriptor := dispatcherFixture(t)
	descriptor.EngineVersion = buildinfo.Version
	writeDispatcherDescriptor(t, root, descriptor)
	put(t, root, "host/main.py", source)
	put(t, root, "host/lib/writer.py", "from pathlib import Path\ndef write_config(root):\n    p=Path(root)/'writer.count'\n    p.write_text(str(int(p.read_text())+1) if p.exists() else '1')\n    (Path(root)/'config.json').write_text('{\"saved\":true}')\n")
	if report := Check(root); !report.Passed {
		t.Fatal(report)
	}
	output := filepath.Join(t.TempDir(), "built")
	result, err := Build(root, output, targets)
	if err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(t.TempDir(), "relocated read only package")
	extractBuild(t, filepath.Join(output, result.Archive), extracted)
	return filepath.Join(extracted, "demo/plugins/demo")
}

func TestDispatcherGeneratedBothHostRoutesAndIsolatedBootstrap(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"codex", "claude"} {
		t.Run(target, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			root := builtDispatcher(t, "from lib.helper import stage\ndef dispatch(context, engine):\n    return {'stage':stage(),'data':engine.read_asset('host/data/settings.json').decode()}\n", []string{target})
			p, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = dispatcherIdentity(p, "demo"); err != nil {
				t.Fatal("normalized record differs", err)
			}
			if _, err = p.Admission("demo"); err == nil {
				t.Fatal("direct admission bypass")
			}
			if report := Check(root); report.Passed {
				t.Fatal("generated distribution is not an authoring source")
			}
			guidance, _ := p.ReadFile("skills/demo/SKILL.md")
			if strings.Count(string(guidance), "plugin dispatch --") != 1 || bytes.Contains(guidance, []byte("plugin run")) || !bytes.Contains(guidance, []byte("--dispatch-provenance")) {
				t.Fatal("competing or missing generated route", string(guidance))
			}
			// This portable control denies new top-level files while preserving all
			// identity-bound entry modes. It is not an enforced read-only mount.
			t.Cleanup(func() { _ = os.Chmod(root, 0755) })
			if err = os.Chmod(root, 0555); err != nil {
				t.Fatal(err)
			}
			hostile := t.TempDir()
			for _, name := range []string{"json.py", "pathlib.py", "sitecustomize.py", "engine_bootstrap.py"} {
				put(t, hostile, name, "raise RuntimeError('hostile import')\n")
			}
			t.Chdir(hostile)
			t.Setenv("PYTHONPATH", hostile)
			t.Setenv("PYTHONHOME", hostile)
			result, err := Dispatch(ctx, python, root, hostile, "original", "demo", json.RawMessage(`{}`), io.Discard, DispatcherOperations{})
			if err != nil || !bytes.Contains(result, []byte(`"stage":"retained"`)) {
				t.Fatal("captured closure failed", string(result), err)
			}
			after, err := Capture(root)
			if err != nil || after.Digest() != p.Digest() {
				t.Fatal("dispatcher changed installed bytes/modes", err)
			}
			tools := t.TempDir()
			put(t, tools, "python3", "#!/bin/sh\nexit 99\n")
			put(t, tools, "gh", "#!"+python+" -ISB\nimport sys\nif sys.argv[1:] == ['attestation','verify','--help']: print('--source-ref --source-digest --signer-digest --signer-workflow --bundle')\nelse: sys.exit('unexpected network operation')\n")
			for _, tool := range []string{"gh", "python3"} {
				if err = os.Chmod(filepath.Join(tools, tool), 0755); err != nil {
					t.Fatal(err)
				}
			}
			archive, digest := fakeBuildEngine(t, python, buildinfo.Version)
			engineArgs := []string{"plugin", "dispatch", "--plugin-root", root, "--workspace", hostile, "--request-id", "original", "--request-file", "REQUEST.json", "demo"}
			args := append([]string{"-I", "-S", "-B", filepath.Join(root, "scripts/agent-workflow"), "exec", "--candidate-archive", archive, "--sha256", digest, "--"}, engineArgs...)
			cmd := exec.CommandContext(ctx, python, args...)
			cmd.Dir, cmd.Env = hostile, append(os.Environ(), "PATH="+tools, "PYTHONPATH="+hostile, "PYTHONHOME="+hostile, "XDG_CACHE_HOME="+canonicalPluginTempDir(t), "AGENT_WORKFLOW_DISPATCH_PYTHON=/foreign/interpreter")
			var out, diagnostic bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &diagnostic
			err = cmd.Run()
			var got struct {
				Args   []string `json:"argv"`
				Python string   `json:"python"`
			}
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 7 || json.Unmarshal(out.Bytes(), &got) != nil || !reflect.DeepEqual(got.Args, engineArgs) {
				t.Fatalf("isolated verified route changed: %s %s %v", &out, &diagnostic, err)
			}
			observed, err := os.Stat(got.Python)
			expected, _ := os.Stat(python)
			if err != nil || !os.SameFile(observed, expected) {
				t.Fatal("bootstrap did not supply its exact interpreter", got.Python, err)
			}
		})
	}
}

const dispatcherConsumer = `import fcntl, hashlib, json, os
from pathlib import Path
from lib.writer import write_config
def dispatch(context, engine):
    data, scope = context['request'], context['scope']
    root = Path(scope['workspace'])
    with (root/'consumer.lock').open('a') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if not data['admit']:
            raise ValueError('semantic rejection')
        journal, staged = root/'intent.json', root/'request.json'
        def persist(record):
            fd=os.open(str(journal)+'.new', os.O_WRONLY|os.O_CREAT|os.O_TRUNC, 0o600)
            with os.fdopen(fd, 'w') as f:
                json.dump(record, f); f.flush(); os.fsync(f.fileno())
            os.replace(str(journal)+'.new', journal)
            fd=os.open(root, os.O_RDONLY)
            try: os.fsync(fd)
            finally: os.close(fd)
        if journal.exists():
            record=json.loads(journal.read_text())
            if record['scope'] != scope or record['derived_root'] != data['derived_root']:
                raise ValueError('original intent differs')
            found=engine.lookup_request(request_id=scope['request_id'], derived_digest=record['derived_digest'])
            if not found['found']:
                raise ValueError('uncertain effects; missing lookup never permits replay')
            record['run_id']=found['retained']['run_id']; persist(record)
            return found['retained']
        identity=engine.package_identity(root=data['derived_root'])
        if data['stop'] == 'before-intent': raise ValueError('before intent')
        record={'scope':scope,'derived_root':data['derived_root'],'derived_digest':identity['digest']}
        persist(record)
        if data['stop'] == 'after-intent': raise ValueError('after intent')
        write_config(root)
        with staged.open('w') as f:
            json.dump({'id':scope['request_id'],'private':data['private']}, f)
            f.flush(); os.fsync(f.fileno())
        record['staged_digest']=hashlib.sha256(staged.read_bytes()).hexdigest(); persist(record)
        if data['stop'] == 'after-stage': raise ValueError('after staging')
        run=engine.start(intent={'scope':scope,'derived_root':record['derived_root'],'derived_digest':record['derived_digest'],'inputs':{'staged':str(staged)}})
        record['run_id']=run['run_id']; persist(record)
        return run
`

func TestDispatcherConsumerJournalOrderingAndReopen(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, boundary := range []string{"reject", "before-intent", "after-intent", "after-stage", "lost-ack", "success", "concurrent"} {
		t.Run(boundary, func(t *testing.T) {
			root := builtDispatcher(t, dispatcherConsumer, []string{"codex", "claude"})
			workspace, derived := t.TempDir(), filepath.Join(t.TempDir(), "specialized package")
			if err = os.CopyFS(derived, os.DirFS(root)); err != nil {
				t.Fatal(err)
			}
			// CopyFS applies the caller's umask instead of retaining source modes.
			// The generated host record binds those modes as well as file bytes.
			if err = filepath.WalkDir(root, func(name string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				relative, err := filepath.Rel(root, name)
				if err != nil {
					return err
				}
				return os.Chmod(filepath.Join(derived, relative), info.Mode().Perm())
			}); err != nil {
				t.Fatal(err)
			}
			put(t, derived, "assets/raw.bin", "specialized")
			p, err := Capture(derived)
			if err != nil {
				t.Fatal(err)
			}
			request, _ := json.Marshal(map[string]any{"admit": boundary != "reject", "stop": boundary, "derived_root": derived, "private": "exact-private-request"})
			var mu sync.Mutex
			starts, ordered := 0, false
			var retained *workflows.DispatchProjection
			ops := DispatcherOperations{
				Lookup: func(context.Context, string) (*workflows.DispatchProjection, error) {
					mu.Lock()
					defer mu.Unlock()
					if retained == nil {
						return nil, sql.ErrNoRows
					}
					return retained, nil
				},
				Start: func(_ context.Context, intent DispatchIntent) (*workflows.DispatchProjection, error) {
					mu.Lock()
					defer mu.Unlock()
					starts++
					stage, _ := os.ReadFile(filepath.Join(workspace, "request.json"))
					writer, _ := os.ReadFile(filepath.Join(workspace, "writer.count"))
					journal, _ := os.ReadFile(filepath.Join(workspace, "intent.json"))
					var staged struct {
						ID      string `json:"id"`
						Private string `json:"private"`
					}
					var intentRecord struct {
						Scope         DispatchScope `json:"scope"`
						DerivedDigest string        `json:"derived_digest"`
						StagedDigest  string        `json:"staged_digest"`
					}
					stageHash := sha256.Sum256(stage)
					ordered = json.Unmarshal(stage, &staged) == nil && staged.ID == "original" && staged.Private == "exact-private-request" && json.Unmarshal(journal, &intentRecord) == nil && intentRecord.Scope == intent.Scope && intentRecord.DerivedDigest == p.Digest() && intentRecord.StagedDigest == hex.EncodeToString(stageHash[:]) && string(writer) == "1" && intent.DerivedRoot == derived && intent.DerivedDigest == p.Digest() && intent.Inputs["staged"] == filepath.Join(workspace, "request.json")
					retained = &workflows.DispatchProjection{Version: 1, RunID: strings.Repeat("a", 32), Status: workflows.RunStatusQueued, Package: workflows.DispatchPackageIdentity{Name: "demo", Version: "1.0.0", EngineVersion: buildinfo.Version, Skill: "demo", Workflow: "workflows/main.yml", Digest: p.Digest(), HostDigest: intent.Scope.HostDigest}, Provenance: intent.Scope.Provenance()}
					if boundary == "lost-ack" || boundary == "concurrent" {
						return nil, fmt.Errorf("lost acknowledgement")
					}
					return retained, nil
				},
			}
			invoke := func() error {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				var diagnostic bytes.Buffer
				_, err := Dispatch(ctx, python, root, workspace, "original", "demo", request, &diagnostic, ops)
				if err != nil {
					return fmt.Errorf("%w: %s", err, &diagnostic)
				}
				return err
			}
			if boundary == "concurrent" {
				done := make(chan error, 2)
				go func() { done <- invoke() }()
				go func() { done <- invoke() }()
				a, b := <-done, <-done
				if (a == nil) == (b == nil) {
					t.Fatal("concurrent lost ack did not reconcile one original", a, b)
				}
			} else {
				first := invoke()
				if (boundary == "success") != (first == nil) {
					t.Fatal("wrong first boundary result", boundary, first)
				}
			}
			second := invoke()
			admitted := boundary == "lost-ack" || boundary == "success" || boundary == "concurrent"
			if admitted != (second == nil) || starts != map[bool]int{true: 1, false: 0}[admitted] || admitted && !ordered {
				t.Fatal("reopen changed effects/identity/order", boundary, second, starts, ordered)
			}
			writer, _ := os.ReadFile(filepath.Join(workspace, "writer.count"))
			configuration, _ := os.ReadFile(filepath.Join(workspace, "config.json"))
			if admitted || boundary == "after-stage" {
				if string(writer) != "1" || string(configuration) != `{"saved":true}` {
					t.Fatal("configuration did not use original single writer", string(writer))
				}
			} else if len(writer) != 0 {
				t.Fatal("configuration ran before admission/staging boundary")
			}
		})
	}
}
