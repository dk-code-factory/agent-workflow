//go:build linux || darwin

package runtimeexec

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

func TestLegacyRootContainerStateAndRotatedLeaseOwnership(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("requires a root controller to verify the selected non-root identity")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	encoded, _ := json.Marshal(root)
	script := `#!` + python + `
import json,pathlib,sys
root=pathlib.Path(` + string(encoded) + `)
a=sys.argv[1:];record=root/'object.json'
if a[0]=='info': print(json.dumps({'ID':'fixture-daemon'}))
elif a[:2]==['context','inspect']:print('[]')
elif a[:2]==['image','inspect']: print(json.dumps([{'Os':'linux','Architecture':'amd64','Config':{'Labels':{'agent-workflow.guardian-protocol':'1'}}}]))
elif a[0]=='create':
 labels=dict(a[i+1].split('=',1) for i,v in enumerate(a) if v=='--label')
 record.write_text(json.dumps({'Id':'b'*64,'Name':a[a.index('--name')+1],'Config':{'Labels':labels}}));print('b'*64)
elif a[:2]==['container','inspect']:
 if record.exists():print('['+record.read_text()+']')
 else:sys.exit(125)
elif a[0]=='ps':
 if record.exists():
  obj=json.loads(record.read_text());print(obj['Id']+' '+obj['Name'])
elif a[0]=='rm':record.unlink()
else:sys.exit(99)
`
	if err = os.WriteFile(filepath.Join(root, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	journal := &networkPreparationJournal{}
	ctx := WithBinding(t.Context(), Binding{Journal: journal, Dir: t.TempDir(), RunID: "run", Owner: "owner", Generation: 1, LogicalID: "step"})
	options := ContainerOptions{Workspace: t.TempDir(), State: t.TempDir(), Root: root}
	if err = os.Chmod(options.State, 0700); err != nil {
		t.Fatal(err)
	}
	policy := Policy{Mode: "container", Runtime: "docker", Image: "sha256:" + strings.Repeat("c", 64), NetworkMode: "none"}
	var owned containerapi.Owner
	options.Owned = func(owner containerapi.Owner) { owned = owner }
	stop, err := PrepareContainer(ctx, exec.CommandContext(ctx, "unused-workload"), policy, options)
	if err != nil || stop == nil || owned.ID == "" {
		t.Fatal("root preparation failed", err)
	}
	defer stop()
	lifetime := filepath.Dir(journal.record.CompletionPath)
	lease := filepath.Join(lifetime, "lease")
	for _, path := range []string{options.State, filepath.Join(options.State, "home"), lifetime, lease} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Uid != 65532 || stat.Gid != 65532 {
			t.Fatalf("selected non-root identity cannot access %s: %d:%d", path, stat.Uid, stat.Gid)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Fatal("private state permissions widened", path, info.Mode())
		}
	}
	// Heartbeats replace the inode. Ownership must survive subsequent writes.
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		raw, err := os.ReadFile(lease)
		if err != nil {
			t.Fatal(err)
		}
		var value struct {
			Sequence uint64 `json:"sequence"`
		}
		if err = json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		if value.Sequence > 1 {
			info, err := os.Stat(lease)
			if err != nil {
				t.Fatal(err)
			}
			stat := info.Sys().(*syscall.Stat_t)
			if stat.Uid != 65532 || stat.Gid != 65532 {
				t.Fatal("rotated lease lost identity", fmt.Sprint(stat.Uid, ":", stat.Gid))
			}
			break
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatal("heartbeat did not rotate")
		}
	}
}
