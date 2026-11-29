package plugins

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func dispatchProtocolFixture(t *testing.T) (DispatchIntent, json.RawMessage) {
	t.Helper()
	roots := []string{}
	for n := 0; n < 2; n++ {
		root, d := dispatcherFixture(t)
		d.Resources = append(d.Resources, "dispatchers")
		writeDispatcherDescriptor(t, root, d)
		put(t, root, DispatcherRecordPath("demo"), `{}`)
		p, err := Capture(root)
		if err != nil {
			t.Fatal(err)
		}
		manifest, _ := p.DispatcherManifest("demo")
		raw, _ := json.Marshal(manifest)
		put(t, root, DispatcherRecordPath("demo"), string(raw))
		if n == 1 {
			put(t, root, "assets/raw.bin", "specialized")
		}
		roots = append(roots, root)
	}
	a, err := Capture(roots[0])
	if err != nil {
		t.Fatal(err)
	}
	b, err := Capture(roots[1])
	if err != nil {
		t.Fatal(err)
	}
	host, err := a.DispatcherManifest("demo")
	if err != nil {
		t.Fatal(err)
	}
	request := json.RawMessage(`{"scope":"original"}`)
	hash := sha256.Sum256(request)
	return DispatchIntent{Scope: DispatchScope{Version: 1, RequestID: "original", RequestDigest: hex.EncodeToString(hash[:]), Skill: "demo", Workspace: t.TempDir(), OriginalRoot: roots[0], OriginalDigest: a.Digest(), HostDigest: host.Digest()}, DerivedRoot: roots[1], DerivedDigest: b.Digest()}, request
}

func dispatchProtocolCall(t *testing.T, operation string, payload any) dispatcherCall {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return dispatcherCall{Version: 1, Operation: operation, Payload: raw}
}

func TestDispatcherProtocolRetainedLookupAfterUncertainStart(t *testing.T) {
	intent, request := dispatchProtocolFixture(t)
	starts := 0
	var admitted *workflows.DispatchProjection
	bridge, err := newDispatcherBridge(intent.Scope, request, dispatcherOperations{
		Start: func(_ context.Context, got DispatchIntent) (*workflows.DispatchProjection, error) {
			starts++
			if got.Scope != intent.Scope || got.DerivedRoot != intent.DerivedRoot || got.DerivedDigest != intent.DerivedDigest {
				t.Fatal("changed dispatch intent")
			}
			admitted = &workflows.DispatchProjection{Version: 1, RunID: strings.Repeat("a", 32), Status: workflows.RunStatusQueued, Package: workflows.DispatchPackageIdentity{Name: "demo", Version: "1.0.0", EngineVersion: "0.2.2", Skill: "demo", Workflow: "workflows/main.yml", Digest: got.DerivedDigest, HostDigest: got.Scope.HostDigest}, Provenance: got.Scope.Provenance()}
			return nil, errors.New("lost acknowledgement")
		},
		Lookup: func(_ context.Context, id string) (*workflows.DispatchProjection, error) {
			if id != "original" {
				t.Fatal("replacement lookup ID")
			}
			if admitted == nil {
				return nil, sql.ErrNoRows
			}
			return admitted, nil
		},
		Inspect: func(_ context.Context, id string) (*workflows.DispatchProjection, error) { return admitted, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	lookup := dispatchProtocolCall(t, "lookup_request", map[string]string{"request_id": "original", "derived_digest": intent.DerivedDigest})
	missing, err := bridge.handle(t.Context(), lookup)
	if err != nil || string(missing) != `{"found":false}` || starts != 0 {
		t.Fatal("missing lookup performed an effect", string(missing), err, starts)
	}
	identity, err := bridge.handle(t.Context(), dispatchProtocolCall(t, "package_identity", map[string]string{"root": intent.DerivedRoot}))
	if err != nil || !strings.Contains(string(identity), intent.DerivedDigest) {
		t.Fatal(string(identity), err)
	}
	start := dispatchProtocolCall(t, "start", intent)
	if _, err = bridge.handle(t.Context(), start); !errors.Is(err, errDispatchUncertain) || starts != 1 {
		t.Fatal("uncertain start not retained", err, starts)
	}
	for _, root := range []string{intent.Scope.OriginalRoot, intent.DerivedRoot} {
		if err = os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = bridge.handle(t.Context(), start); !errors.Is(err, errDispatchUncertain) || starts != 1 {
		t.Fatal("uncertain start recaptured or retried", err, starts)
	}
	reopened, err := newDispatcherBridge(intent.Scope, request, bridge.ops)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := reopened.handle(t.Context(), lookup)
	if err != nil || !strings.Contains(string(retained), admitted.RunID) || starts != 1 {
		t.Fatal("reopen lost original identities", string(retained), err, starts)
	}
	if _, err = reopened.handle(t.Context(), dispatchProtocolCall(t, "inspect_run", map[string]string{"run_id": admitted.RunID, "derived_digest": intent.DerivedDigest})); err != nil {
		t.Fatal(err)
	}
	original := *admitted
	for _, mismatch := range []string{"request", "content", "workspace", "source", "host", "skill", "derived", "run", "metadata", "package host"} {
		changed := original
		switch mismatch {
		case "request":
			changed.Provenance.RequestID = "foreign"
		case "content":
			changed.Provenance.RequestDigest = strings.Repeat("f", 64)
		case "workspace":
			changed.Provenance.WorkspaceDigest = strings.Repeat("f", 64)
		case "source":
			changed.Provenance.SourceDigest = strings.Repeat("f", 64)
		case "host":
			changed.Provenance.HostDigest = strings.Repeat("f", 64)
		case "skill":
			changed.Package.Skill = "foreign"
		case "derived":
			changed.Package.Digest = strings.Repeat("f", 64)
		case "run":
			changed.RunID = "foreign"
		case "metadata":
			changed.Package.Name = ""
		case "package host":
			changed.Package.HostDigest = strings.Repeat("f", 64)
		}
		admitted = &changed
		if _, err = reopened.handle(t.Context(), lookup); err == nil || starts != 1 {
			t.Fatal("foreign retained identity accepted", mismatch, err, starts)
		}
	}
}

func TestDispatcherProtocolRejectsBeforeStart(t *testing.T) {
	for _, failure := range []string{"request content", "request ID", "request digest", "workspace", "skill", "original root", "source digest", "host digest", "derived digest", "derived root", "source bytes", "derived bytes", "host bytes", "resigned host", "missing record", "unknown field", "duplicate field", "nested payload", "oversized payload", "version", "shell operation", "secret value", "lookup foreign ID"} {
		t.Run(failure, func(t *testing.T) {
			intent, request := dispatchProtocolFixture(t)
			calls := 0
			bridge, err := newDispatcherBridge(intent.Scope, request, dispatcherOperations{Start: func(context.Context, DispatchIntent) (*workflows.DispatchProjection, error) { calls++; return nil, nil }, Lookup: func(context.Context, string) (*workflows.DispatchProjection, error) { calls++; return nil, nil }})
			if err != nil {
				t.Fatal(err)
			}
			changed := intent
			switch failure {
			case "request content":
				if _, err = newDispatcherBridge(intent.Scope, json.RawMessage(`{"scope":"changed"}`), bridge.ops); err == nil {
					t.Fatal("changed request accepted")
				}
				return
			case "request ID":
				changed.Scope.RequestID = "replacement"
			case "request digest":
				changed.Scope.RequestDigest = strings.Repeat("f", 64)
			case "workspace":
				changed.Scope.Workspace = t.TempDir()
			case "skill":
				changed.Scope.Skill = "foreign"
			case "original root":
				changed.Scope.OriginalRoot = changed.DerivedRoot
			case "source digest":
				changed.Scope.OriginalDigest = strings.Repeat("f", 64)
			case "host digest":
				changed.Scope.HostDigest = strings.Repeat("f", 64)
			case "derived digest":
				changed.DerivedDigest = strings.Repeat("f", 64)
			case "derived root":
				changed.DerivedRoot = "relative"
			case "source bytes":
				put(t, intent.Scope.OriginalRoot, "assets/raw.bin", "changed source")
			case "derived bytes":
				put(t, intent.DerivedRoot, "assets/raw.bin", "changed derived")
			case "host bytes":
				put(t, intent.DerivedRoot, "host/main.py", "raise RuntimeError('changed')\n")
			case "resigned host":
				put(t, intent.DerivedRoot, "host/main.py", "raise RuntimeError('changed')\n")
				p, captureErr := Capture(intent.DerivedRoot)
				if captureErr != nil {
					t.Fatal(captureErr)
				}
				manifest, _ := p.DispatcherManifest("demo")
				raw, _ := json.Marshal(manifest)
				put(t, intent.DerivedRoot, DispatcherRecordPath("demo"), string(raw))
				p, captureErr = Capture(intent.DerivedRoot)
				if captureErr != nil {
					t.Fatal(captureErr)
				}
				changed.DerivedDigest = p.Digest()
			case "missing record":
				if err = os.Remove(intent.DerivedRoot + "/" + DispatcherRecordPath("demo")); err != nil {
					t.Fatal(err)
				}
			case "secret value":
				changed.SecretRefs = map[string]string{"TOKEN": "literal secret value"}
			}
			call := dispatchProtocolCall(t, "start", changed)
			switch failure {
			case "unknown field":
				call.Payload = append(call.Payload[:len(call.Payload)-1], []byte(`,"command":"sh"}`)...)
			case "duplicate field":
				call.Payload = append(call.Payload[:len(call.Payload)-1], []byte(`,"derived_digest":"`+intent.DerivedDigest+`"}`)...)
			case "nested payload":
				call.Payload = json.RawMessage(strings.Repeat("[", 129) + `0` + strings.Repeat("]", 129))
			case "oversized payload":
				call.Payload = json.RawMessage(`"` + strings.Repeat("x", dispatcherFrameLimit) + `"`)
			case "version":
				call.Version = 2
			case "shell operation":
				call.Operation = "shell"
			case "lookup foreign ID":
				call = dispatchProtocolCall(t, "lookup_request", map[string]string{"request_id": "foreign", "derived_digest": intent.DerivedDigest})
			}
			if _, err = bridge.handle(t.Context(), call); err == nil || calls != 0 {
				t.Fatal("rejection crossed engine boundary", err, calls)
			}
		})
	}
}
