package workflows

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

const helperSourceOwnerQuery = `{"operation":"get_current_source_mount_v2"}`

// SCRIPTED Podman process exercises actual launch/session/capability/native
// source proofs. It provides no physical KeepID/kernel/container evidence.
func sourceOwnerFixture(t *testing.T) *sourceMountFixture {
	t.Helper()
	api := sourceMountAPIFixture(t)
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
if a[0]=='info': print(json.dumps({'host':{'hostname':'owner-source-fixture'},'store':{'graphRoot':str(root)}}))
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
	api.selection = containerapi.Selection{Transport: containerapi.PodmanCLI, Executable: script, Environment: []string{"PATH=" + os.Getenv("PATH")}}
	r, err := containerapi.Open(api.selection)
	if err != nil {
		t.Fatal(err)
	}
	api.selection.Identity, err = r.Identity(t.Context())
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	policy := &runtimeexec.Policy{Mode: "container", Image: "fixture", UID: &uid, GID: &gid}
	f := sourceMountEndpointWithPolicy(t, api, policy)
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	t.Cleanup(cancel)
	f.ctx = ctx
	return f
}
func sourceOwnerLink(t *testing.T, f *sourceMountFixture) (*taskStateDescriptor, *helperSourceLaunch, context.Context) {
	t.Helper()
	d, h, ctx := f.capability(t, "bindings")
	pin, err := h.prepare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := f.launch(t, ctx, pin)
	if err = h.link(ctx, session, pin); err != nil {
		t.Fatal(err)
	}
	return d, h, ctx
}
func TestHelperSourceMountOwnerV2ExactWireAndFreshFamily(t *testing.T) {
	f := sourceOwnerFixture(t)
	d, h, _ := sourceOwnerLink(t, f)
	code, raw := taskStateRPC(t, f.service, d.Token, helperSourceOwnerQuery)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	var got HelperSourceMountOwnerEvidence
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if len(fields) != 8 || got.Version != 2 || got.Kind != "helper-source-mount-v2" || got.ExecutionAuthority != "none" || got.SourceMount.Version != 2 || got.SourceMount.Mapping != "identity-relative-v1" || got.SourceMount.OwnerMapping.Version != 1 || got.SourceMount.OwnerMapping.Kind != "local-podman-keepid-engine-owner-v1" || got.SourceMount.OwnerMapping.UID != os.Getuid() || got.SourceMount.OwnerMapping.GID != os.Getgid() || got.CaptureIdentity != f.capture.Identity() {
		t.Fatal(string(raw))
	}
	// V1 remains its original eight-field bytes/schema and never contains mapping.
	if code, old := taskStateRPC(t, f.service, d.Token, helperSourceMountQuery); code != http.StatusOK || strings.Contains(string(old), "owner_mapping") || !strings.Contains(string(old), `"version":1`) {
		t.Fatal(code, string(old))
	}
	if err := h.close(); err != nil {
		t.Fatal(err)
	}
	if code, _ := taskStateRPC(t, f.service, d.Token, helperSourceOwnerQuery); code != http.StatusUnauthorized {
		t.Fatal("revoked capability", code)
	}
}
func TestHelperSourceMountOwnerV2StrictOperationAndUnassociatedRefusal(t *testing.T) {
	f := sourceMountEndpoint(t)
	d, _, _ := f.capability(t, "bindings")
	for _, body := range []string{`{"operation":"get_current_source_mount_v2","uid":1000}`, `{"operation":"get_current_source_mount_v2","path":"/etc"}`, `{"operation":"get_current_source_mount_v2","operation":"get_current_source_mount_v2"}`, `{"Operation":"get_current_source_mount_v2"}`, helperSourceOwnerQuery + `{}`} {
		if code, _ := taskStateRPC(t, f.service, d.Token, body); code != http.StatusBadRequest {
			t.Fatal(body, code)
		}
	}
	if code, _ := taskStateRPC(t, f.service, d.Token, helperSourceOwnerQuery); code == http.StatusOK {
		t.Fatal("unassociated capability accepted")
	}
}
func TestHelperSourceMountOwnerV2UnsupportedSessionPreservesV1(t *testing.T) {
	f := sourceMountEndpoint(t)
	d, _, _ := sourceOwnerLink(t, f)
	if code, _ := taskStateRPC(t, f.service, d.Token, helperSourceOwnerQuery); code == http.StatusOK {
		t.Fatal("Docker mapping accepted")
	}
	if code, raw := taskStateRPC(t, f.service, d.Token, helperSourceMountQuery); code != http.StatusOK {
		t.Fatal("v1 changed", code, string(raw))
	}
}
func TestHelperSourceMountOwnerV2CurrentAuthorityInjuriesRefuse(t *testing.T) {
	for _, injury := range []string{"generation", "cancel", "source"} {
		t.Run(injury, func(t *testing.T) {
			f := sourceOwnerFixture(t)
			d, h, ctx := sourceOwnerLink(t, f)
			if code, raw := taskStateRPC(t, f.service, d.Token, helperSourceOwnerQuery); code != http.StatusOK {
				t.Fatal(code, string(raw))
			}
			switch injury {
			case "generation":
				defer f.store.db.ExecContext(context.WithoutCancel(ctx), `UPDATE runs SET generation=generation-1 WHERE id=?`, f.ac.RunID)
				if _, err := f.store.db.ExecContext(ctx, `UPDATE runs SET generation=generation+1 WHERE id=?`, f.ac.RunID); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				h.capability.cancel()
			case "source":
				root, err := f.store.assetBundleDirectory(&h.capability.source.pin.source)
				if err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(root, "files", "workflows", "helpers", "action.py")
				if err = os.Chmod(name, 0644); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(name, []byte("foreign"), 0444); err != nil {
					t.Fatal(err)
				}
				if err = os.Chmod(name, 0444); err != nil {
					t.Fatal(err)
				}
				if raw, err := os.ReadFile(name); err != nil || string(raw) != "foreign" {
					t.Fatal("injury was not actual", err)
				}
			}
			if code, _ := taskStateRPC(t, f.service, d.Token, helperSourceOwnerQuery); code == http.StatusOK {
				t.Fatal("injured current/source accepted")
			}
		})
	}
}
