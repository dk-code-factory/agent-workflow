package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

const helperSourceMountQuery = `{"operation":"get_current_source_mount_v1"}`

// Only the Docker HTTP boundary is SCRIPTED. LaunchContainer, durable invocation
// admission, source handles and capability/journal proofs are actual production
// code. No container workload or kernel mount qualification is claimed.
type sourceMountAPI struct {
	mu        sync.Mutex
	objects   map[string]*containerapi.Object
	requests  []map[string]any
	selection containerapi.Selection
	image     containerapi.Image
	guardian  runtimeexec.GuardianAsset
}

func sourceMountAPIFixture(t *testing.T) *sourceMountAPI {
	t.Helper()
	socket := filepath.Join(testutil.SocketDir(t), "api.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	api := &sourceMountAPI{objects: map[string]*containerapi.Object{}, selection: containerapi.Selection{Transport: containerapi.DockerSDK, Endpoint: "unix://" + socket, Identity: "source-mount-scripted-daemon"}, image: containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}}
	data := make([]byte, 64)
	copy(data, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(data[16:], 2)
	binary.LittleEndian.PutUint16(data[18:], 62)
	binary.LittleEndian.PutUint32(data[20:], 1)
	binary.LittleEndian.PutUint16(data[52:], 64)
	name := filepath.Join(t.TempDir(), "scripted-guardian-header")
	if err = os.WriteFile(name, data, 0755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	api.guardian = runtimeexec.GuardianAsset{Path: name, SHA256: hex.EncodeToString(sum[:]), Platform: "linux/amd64"}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
			return
		case path == "/info":
			fmt.Fprintf(w, `{"ID":%q}`, api.selection.Identity)
			return
		case strings.HasPrefix(path, "/images/"):
			fmt.Fprintf(w, `{"Id":%q,"Os":"linux","Architecture":"amd64","Config":{}}`, api.image.ID)
			return
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		switch {
		case path == "/containers/create":
			var q map[string]any
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
				http.Error(w, "decode", 500)
				return
			}
			api.requests = append(api.requests, q)
			labels := map[string]string{}
			for k, v := range q["Labels"].(map[string]any) {
				labels[k] = v.(string)
			}
			object := &containerapi.Object{ID: fmt.Sprintf("%064x", len(api.requests)), Name: r.URL.Query().Get("name"), Labels: labels}
			api.objects[object.Name] = object
			fmt.Fprintf(w, `{"Id":%q}`, object.ID)
		case r.Method == http.MethodDelete:
			for name, object := range api.objects {
				if strings.Contains(path, object.ID) || strings.Contains(path, name) {
					delete(api.objects, name)
				}
			}
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/json"):
			var found *containerapi.Object
			for name, object := range api.objects {
				if strings.Contains(path, name) || strings.Contains(path, object.ID) {
					found = object
					break
				}
			}
			if found == nil {
				http.Error(w, "absent", 404)
				return
			}
			fmt.Fprintf(w, `{"Id":%q,"Name":%q,"Config":{"Labels":`, found.ID, "/"+found.Name)
			_ = json.NewEncoder(w).Encode(found.Labels)
			fmt.Fprint(w, `},"State":{"Running":false}}`)
		default:
			t.Errorf("unexpected scripted runtime operation %s %s", r.Method, path)
			http.Error(w, "unexpected", 500)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	return api
}

type sourceMountBoundary struct {
	*nativeDependencyBoundary
	api    *sourceMountAPI
	policy *runtimeexec.Policy
}

func (b *sourceMountBoundary) CheckDefinitions(all map[string]*Workflow) error {
	for _, w := range all {
		for id, job := range w.Jobs {
			if job.Container != nil {
				policy := runtimeexec.Policy{Mode: "container", Image: "fixture"}
				if b.policy != nil {
					policy = *b.policy
				}
				job.Container.Implementation = &ContainerImplementation{ContractVersion: 1, Selection: b.api.selection, Image: b.api.image, Guardian: b.api.guardian, Policy: policy}
				w.Jobs[id] = job
			}
		}
	}
	return b.executor.pinHelperBundles(context.Background(), all)
}

type sourceMountFixture struct {
	service        *taskStateService
	store          *SQLiteStore
	executor       *Executor
	ctx            context.Context
	ac             ActionContext
	capture        *NativePlanCapture
	implementation *ContainerImplementation
	api            *sourceMountAPI
	actions        []ActionContext
}

func sourceMountEndpoint(t *testing.T, nested ...bool) *sourceMountFixture {
	t.Helper()
	return sourceMountEndpointWithPolicy(t, sourceMountAPIFixture(t), nil, nested...)
}

func sourceMountEndpointWithPolicy(t *testing.T, api *sourceMountAPI, policy *runtimeexec.Policy, nested ...bool) *sourceMountFixture {
	t.Helper()
	source := `jobs:
  accept:
    container: {files: [helpers/]}
    steps:
      - id: accept
        argv: [python3, /actions/helpers/action.py]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
        input: {}
`
	if len(nested) == 1 && nested[0] {
		source = `jobs:
  accept:
    container: {files: [helpers/]}
    steps:
      - id: logical_outer
        sequence:
          - id: nested_leaf
            argv: [python3, /actions/helpers/action.py]
            protocol: action-v1
            effect: read_only
            input-schema: {type: object}
            output-schema: {type: object}
            input: {}
      - sequence:
          - id: sibling_explicit
            argv: [python3, /actions/helpers/action.py]
            protocol: action-v1
            effect: read_only
            input-schema: {type: object}
            output-schema: {type: object}
            input: {}
`
	}
	var ac ActionContext
	var actual []ActionContext
	e, store, _, boundary, req := nativeDependencyFixture(t, source, func(_ context.Context, _ *taskStateService, received ActionContext) error {
		ac = received
		actual = append(actual, received)
		return nil
	})
	e.Boundary = &sourceMountBoundary{nativeDependencyBoundary: boundary, api: api, policy: policy}
	req.runID = randomID()
	e.bundleOrigin, e.nativePlan = req.runID, req.NativePlan
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || ac.AttemptID == "" {

		t.Fatal(run, err, ac)
	}
	run.Status = RunStatusInterrupted
	if err = store.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	run, err = store.QueueResume(t.Context(), run.ID, "source-mount-observation", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = RunStatusRunning
	if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx := fenceContext(t.Context(), run)
	ctx = runtimeexec.WithBinding(ctx, runtimeexec.Binding{Journal: store, Dir: store.Dir, RunID: run.ID, Owner: run.Owner, Generation: run.Generation, LogicalID: "source-mount-hook"})
	s, err := e.newTaskStateService(ctx)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	t.Cleanup(func() { _ = s.close() })
	_, snap, _, err := store.loadNativePlanCheckpoint(ctx, ac.RunID)
	if err != nil {
		t.Fatal(err)
	}
	return &sourceMountFixture{s, store, e, ctx, ac, req.NativePlan.Capture, snap.Definitions[run.WorkflowRef].Jobs[ac.JobID].Container.Implementation, api, actual}
}

func (f *sourceMountFixture) capability(t *testing.T, phase string) (*taskStateDescriptor, *helperSourceLaunch, context.Context) {
	t.Helper()
	d, revoke, err := f.service.capability(f.ctx, phase, f.ac)
	if err != nil {
		t.Fatal(err)
	}
	f.service.mu.Lock()
	c := f.service.caps[d.Token]
	f.service.mu.Unlock()
	h := &helperSourceLaunch{service: f.service, capability: c, invocation: *c.invocation, implementation: f.implementation, revoke: revoke}
	t.Cleanup(func() { _ = h.close() })
	return d, h, c.ctx
}
func (f *sourceMountFixture) launch(t *testing.T, ctx context.Context, pin *jobSourcePin) *runtimeexec.ContainerSession {
	t.Helper()
	o, err := f.executor.launchOptions(ctx, f.implementation, []string{"not-started"})
	if err != nil {
		t.Fatal(err)
	}
	o.CapturedSource = pin.handle
	session, err := runtimeexec.LaunchContainer(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	return session
}

func TestHelperSourceMountOperationOnlyAndMissingAssociation(t *testing.T) {
	f := sourceMountEndpoint(t)
	d, _, _ := f.capability(t, "bindings")
	for _, body := range []string{`{"operation":"get_current_source_mount_v1","path":"/etc/passwd"}`, `{"operation":"get_current_source_mount_v1","version":1}`, `{"operation":"get_current_source_mount_v1","operation":"get_current_source_mount_v1"}`, `{"Operation":"get_current_source_mount_v1"}`, helperSourceMountQuery + `{}`} {
		if code, raw := taskStateRPC(t, f.service, d.Token, body); code != http.StatusBadRequest {
			t.Fatal("selector accepted", code, string(raw))
		}
	}
	if code, raw := taskStateRPC(t, f.service, d.Token, helperSourceMountQuery); code != http.StatusConflict {
		t.Fatal("unassociated source capability accepted", code, string(raw))
	}
	if code, raw := taskStateRPC(t, f.service, d.Token, helperSourceClosureQuery); code != http.StatusOK {
		t.Fatal("old full-source operation changed", code, string(raw))
	}
}

func TestHelperSourceMountIndependentCapabilitiesUseActualDifferentSessions(t *testing.T) {
	f := sourceMountEndpoint(t)
	d1, h1, ctx1 := f.capability(t, "bindings")
	d2, h2, ctx2 := f.capability(t, "validate_checkpoint")
	pin1, err := h1.prepare(ctx1)
	if err != nil {
		t.Fatal(err)
	}
	pin2, err := h2.prepare(ctx2)
	if err != nil {
		t.Fatal(err)
	}
	session1, session2 := f.launch(t, ctx1, pin1), f.launch(t, ctx2, pin2)
	if err = h1.link(ctx1, session1, pin1); err != nil {
		t.Fatal(err)
	}
	if err = h2.link(ctx2, session2, pin2); err != nil {
		t.Fatal(err)
	}
	if session1.Owner.ID == session2.Owner.ID || pin1.handle == pin2.handle || h1.capability.source.session == h2.capability.source.session {
		t.Fatal("shared endpoint installed a global latest source binding")
	}
	for _, d := range []*taskStateDescriptor{d1, d2} {
		code, raw := taskStateRPC(t, f.service, d.Token, helperSourceMountQuery)
		var got HelperSourceMountEvidence
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Kind != "helper-source-mount-v1" || got.ExecutionAuthority != "none" || got.SourceMount.MountRoot != process.CapturedSourceMount || got.SourceMount.Mapping != "identity-relative-v1" || got.CaptureIdentity != f.capture.Identity() || got.SourceManifest.ID != f.capture.SourceManifest().ID || len(raw) > 1<<20 {
			t.Fatal("metadata", code, string(raw))
		}
		var fields map[string]any
		_ = json.Unmarshal(raw, &fields)
		if len(fields) != 8 || fields["sources"] != nil || strings.Contains(string(raw), f.store.Dir) {
			t.Fatal("source payload or host path exposed", string(raw))
		}
	}
	if err = h1.link(ctx1, session2, pin2); err == nil {
		t.Fatal("capability link could be overwritten")
	}
	if err = h1.close(); err != nil {
		t.Fatal(err)
	}
	if code, _ := taskStateRPC(t, f.service, d1.Token, helperSourceMountQuery); code != http.StatusUnauthorized {
		t.Fatal("revoked source capability survived")
	}
	if code, raw := taskStateRPC(t, f.service, d2.Token, helperSourceMountQuery); code != http.StatusOK {
		t.Fatal("other capability lost independent association", code, string(raw))
	}
}

func TestHelperSourceMountResidentFreshHookRequiresSameCoordinate(t *testing.T) {
	f := sourceMountEndpoint(t)
	_, snap, _, err := f.store.loadNativePlanCheckpoint(f.ctx, f.ac.RunID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.executor.newJobCapturedSource(f.ctx, RunRequest{runID: f.ac.RunID, Ref: "workflows/main.yml", iteration: f.ac.Iteration, nativePlanBinding: snap.NativePlan}, f.ac.JobID, snap.Definitions["workflows/main.yml"].Jobs[f.ac.JobID])
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	d1, h1, ctx1 := f.capability(t, "execute")
	read, err := p.prepare(ctx1, f.executor)
	if err != nil {
		t.Fatal(err)
	}
	defer read.pin.handle.Close()
	if err = h1.prepareResident(ctx1, read); err != nil {
		t.Fatal(err)
	}
	session := f.launch(t, ctx1, read.pin)
	if err = h1.link(ctx1, session, read.pin); err != nil {
		t.Fatal(err)
	}
	if err = h1.linkResident(ctx1, session, read.pin); err != nil {
		t.Fatal("initial same hook double invocation of launch seam", err)
	}
	if err = h1.close(); err != nil {
		t.Fatal(err)
	}
	d2, h2, ctx2 := f.capability(t, "execute")
	if err = h2.linkResident(ctx2, session, read.pin); err != nil {
		t.Fatal("fresh hook could not join live job owner scope", err)
	}
	if code, _ := taskStateRPC(t, f.service, d1.Token, helperSourceMountQuery); code != http.StatusUnauthorized {
		t.Fatal("prior hook token survived")
	}
	if code, raw := taskStateRPC(t, f.service, d2.Token, helperSourceMountQuery); code != http.StatusOK {
		t.Fatal(code, string(raw))
	}
	_, wrong, ctx3 := f.capability(t, "execute")
	foreign := *read.pin
	foreign.coordinate.iteration++
	if err = wrong.link(ctx3, session, &foreign); err == nil {
		t.Fatal("foreign original iteration joined resident source")
	}
}

func TestHelperSourceMountClosedSessionAndFreshSourceInjuriesRefuse(t *testing.T) {
	for _, injury := range []string{"closed", "source-bytes", "owner", "finalizing", "admission", "current-policy", "foreign-session-owner", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			f := sourceMountEndpoint(t)
			d, h, ctx := f.capability(t, "bindings")
			pin, err := h.prepare(ctx)
			if err != nil {
				t.Fatal(err)
			}
			session := f.launch(t, ctx, pin)
			if err = h.link(ctx, session, pin); err != nil {
				t.Fatal(err)
			}
			fence := ctx.Value(fenceKey{}).(executionFence)
			switch injury {
			case "closed":
				if err = session.Close(); err != nil {
					t.Fatal(err)
				}
			case "source-bytes":
				dir, err := f.store.assetBundleDirectory(&pin.source)
				if err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(dir, "files", "workflows/helpers/action.py")
				if err = os.Chmod(name, 0644); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(name, []byte("foreign source"), 0644); err != nil {
					t.Fatal(err)
				}
				if err = os.Chmod(name, 0444); err != nil {
					t.Fatal(err)
				}
			case "owner":
				_, err = f.store.db.Exec("UPDATE runs SET owner='foreign' WHERE id=?", fence.id)
			case "finalizing":
				_, err = f.store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=? AND generation=?", fence.id, fence.generation)
			case "admission":
				_, err = f.store.db.Exec("DELETE FROM admission_requests")
			case "current-policy":
				f.executor.Agents.(*envelopeExecutionEngine).denied = true
			case "foreign-session-owner":
				session.Owner.ID = strings.Repeat("f", 64)
			case "canceled":
				h.capability.cancel()
			}
			if err != nil {
				t.Fatal(err)
			}
			code, raw := taskStateRPC(t, f.service, d.Token, helperSourceMountQuery)
			if code != http.StatusConflict && code != http.StatusUnauthorized {
				t.Fatal("changed association accepted", code, string(raw))
			}
			// Restore only the SCRIPTED owner field so fixture cleanup can prove
			// actual API absence; this is never a recovery/source acceptance.
			if injury == "foreign-session-owner" {
				session.Owner.ID = fmt.Sprintf("%064x", 1)
			}
		})
	}
}

func TestHelperSourceMountPureMetadataKeepsOriginalLargeSourceRefusal(t *testing.T) {
	_, store, run, ctx, ac, capture := sourceClosureEndpoint(t)
	_, snap, err := store.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
	if err != nil {
		t.Fatal(err)
	}
	record := capture.Record()
	record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "large-nonsecret", Mode: 0644, Data: []byte(strings.Repeat("x", 800000))}})
	changed, err := CaptureNativePlan(t.Context(), record.Sources, record.Selection)
	if err != nil {
		t.Fatal(err)
	}
	if full, err := helperSourceClosure(ctx, current, changed, snap); full != nil || err == nil {
		t.Fatal("original large source refusal changed", full, err)
	}
	v := &helperSourceObservation{current: current, capture: changed, snapshot: snap, launch: &jobSourceLaunchRead{pin: &jobSourcePin{source: *changed.SourceManifest()}}}
	metadata, err := v.metadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(metadata)
	if len(raw) >= 1<<20 || !reflect.DeepEqual(metadata.SourceManifest, changed.SourceManifest()) {
		t.Fatal("pure metadata changed original inventory")
	}
}

func TestHelperSourceMountMetadataOverflowStopsBeforeActualCreate(t *testing.T) {
	_, store, run, ctx, ac, capture := sourceClosureEndpoint(t)
	_, snap, err := store.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "bindings"})
	if err != nil {
		t.Fatal(err)
	}
	record := capture.Record()
	prefix := strings.Repeat(strings.Repeat("p", 200)+"/", 7)
	for i := 0; i < 900; i++ {
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: prefix + fmt.Sprintf("f%04d", i), Mode: 0644, Data: []byte{}}})
	}
	changed, err := CaptureNativePlan(t.Context(), record.Sources, record.Selection)
	if err != nil {
		t.Fatal(err)
	}
	v := &helperSourceObservation{current: current, capture: changed, snapshot: snap, launch: &jobSourceLaunchRead{pin: &jobSourcePin{source: *changed.SourceManifest()}}}
	if got, err := v.metadata(ctx); got != nil || err == nil || !strings.Contains(err.Error(), "protocol limit") {
		t.Fatal("oversized metadata accepted", got, err)
	}
}

func TestHelperSourceMountRevocationJoinsBlockedActualReadBeforeHandleClose(t *testing.T) {
	f := sourceMountEndpoint(t)
	d, h, ctx := f.capability(t, "bindings")
	pin, err := h.prepare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := f.launch(t, ctx, pin)
	if err = h.link(ctx, session, pin); err != nil {
		t.Fatal(err)
	}
	// Holding the real single SQLite connection makes the actual server read
	// wait after taking its capability lock. Cancellation must release it.
	tx, err := f.store.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	before := f.store.db.Stats().WaitCount
	type response struct {
		code int
		raw  []byte
		err  error
	}
	finished := make(chan response, 1)
	callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	go func() {
		code, raw, err := taskStateRPCRequest(callCtx, f.service, d.Token, helperSourceMountQuery)
		finished <- response{code, raw, err}
	}()
	for f.store.db.Stats().WaitCount <= before {
		select {
		case <-callCtx.Done():
			t.Fatal("actual request never blocked on SQLite", callCtx.Err())
		default:
			runtime.Gosched()
		}
	}
	if err = h.close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-finished:
		if got.code == http.StatusOK {
			t.Fatal("revoked blocked request returned stale source", string(got.raw))
		}
	case <-callCtx.Done():
		t.Fatal("revocation did not join actual reader", callCtx.Err())
	}
	if err = pin.handle.Check(f.ctx); err == nil {
		t.Fatal("joined independent handle remained open")
	}
}

func TestHelperSourceMountExpiredOperationDoesNotCreateOrLink(t *testing.T) {
	f := sourceMountEndpoint(t)
	_, h, ctx := f.capability(t, "bindings")
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if pin, err := h.prepare(expired); pin != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expired source preparation accepted", pin, err)
	}
	f.api.mu.Lock()
	creates := len(f.api.requests)
	f.api.mu.Unlock()
	if creates != 0 || h.capability.source != nil {
		t.Fatal("expired original end reached physical create or grant")
	}
}

func TestHelperSourceMountInstalledEligibilityKeepsGenericNativeCompatibility(t *testing.T) {
	e, store, _, _, req := boundExecutionFixture(t)
	run, err := e.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Prepare executes on a private executor copy. Reconstruct the same actual
	// generic capture from its owned retained binding for this source control.
	e.nativePlan, err = store.ReadNativePlanExecution(t.Context(), run.ID, run.NativePlanSHA)
	if err != nil {
		t.Fatal(err)
	}
	if run.NativePlanSHA == "" || e.nativePlan == nil || e.installedSourceMountRequired() {
		t.Fatal("genuine generic native fixture acquired installed source resource", run.NativePlanSHA, e.nativePlan, err)
	}
	genericJob := Job{Container: &JobContainer{Implementation: &ContainerImplementation{}}, Steps: []Step{{Protocol: ContainerActionV1}}}
	_, snap, _, err := store.loadNativePlanCheckpoint(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := e.newJobCapturedSource(t.Context(), RunRequest{runID: run.ID, Ref: run.WorkflowRef, iteration: 1, nativePlanBinding: snap.NativePlan}, "generic", genericJob)
	if err != nil || pin != nil {
		t.Fatal("generic native launch compatibility changed", pin, err)
	}
	f := sourceMountEndpoint(t)
	if !f.executor.installedSourceMountRequired() {
		t.Fatal("actual installed capture not eligible")
	}
	// Removing the retained native binding is never permission to route an
	// installed dispatcher helper through legacy mounts.
	pin, err = f.executor.newJobCapturedSource(f.ctx, RunRequest{runID: f.ac.RunID, Ref: "workflows/main.yml", iteration: f.ac.Iteration}, f.ac.JobID, genericJob)
	if err == nil || pin != nil {
		t.Fatal("installed missing binding downgraded to generic legacy", pin, err)
	}
	// The actual restored capture still declares Dispatch if the in-memory
	// owned package projection is absent; eligibility alone grants no proof.
	prior := f.executor.packageBinding
	f.executor.packageBinding = nil
	if !f.executor.installedSourceMountRequired() {
		t.Fatal("lost package projection bypassed installed capture gate")
	}
	f.executor.packageBinding = prior
}

func TestHelperSourceMountNestedPhysicalIDsUseActualJournalAndKeepOldRefusal(t *testing.T) {
	f := sourceMountEndpoint(t, true)
	if len(f.actions) != 2 || f.actions[0].StepID != "nested_leaf" || f.actions[1].StepID != "sibling_explicit" {
		t.Fatal("actual interpreter physical step mapping differs", f.actions)
	}
	for _, ac := range f.actions {
		var journalID string
		if err := f.store.db.QueryRow("SELECT step_id FROM attempts WHERE id=?", ac.AttemptID).Scan(&journalID); err != nil || journalID != ac.StepID {
			t.Fatal("missing actual nested physical journal", journalID, ac, err)
		}
		f.ac = ac
		d, h, ctx := f.capability(t, "bindings")
		pin, err := h.prepare(ctx)
		if err != nil {
			t.Fatal("mount-only nested source metadata", err)
		}
		session := f.launch(t, ctx, pin)
		if err = h.link(ctx, session, pin); err != nil {
			t.Fatal(err)
		}
		if code, raw := taskStateRPC(t, f.service, d.Token, helperSourceMountQuery); code != http.StatusOK {
			t.Fatal(code, string(raw))
		}
		if code, raw := taskStateRPC(t, f.service, d.Token, helperSourceClosureQuery); code != http.StatusConflict {
			t.Fatal("old source-v1 nested refusal broadened", code, string(raw))
		}
		if err = h.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHelperSourceMountNestedForeignSiblingCannotReplaceActualCapability(t *testing.T) {
	f := sourceMountEndpoint(t, true)
	f.ac = f.actions[0]
	_, h, ctx := f.capability(t, "bindings")
	pin, err := h.prepare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := f.launch(t, ctx, pin)
	// The other sibling is a real valid authored helper with the SAME bundle.
	// Its existence cannot replace this actual hook's original invocation.
	h.capability.mu.Lock()
	foreign := *h.capability.invocation
	foreign.action = helperCoordinate(f.actions[1])
	h.capability.invocation = &foreign
	h.capability.mu.Unlock()
	if err = h.link(ctx, session, pin); err == nil {
		t.Fatal("foreign valid sibling replaced original hook")
	}
	if h.capability.source != nil {
		t.Fatal("foreign sibling created a source grant")
	}
}

func TestHelperSourceMountNestedPureAmbiguityAndPositionInjuriesRefuse(t *testing.T) {
	f := sourceMountEndpoint(t, true)
	f.ac = f.actions[0]
	_, h, ctx := f.capability(t, "bindings")
	v, err := f.service.observeHelperSource(ctx, h.capability.invocation)
	if err != nil {
		t.Fatal(err)
	}
	for _, injury := range []string{"duplicate-retained-id", "foreign-leaf", "retained-position", "ordinary-command", "wrong-bundle-origin", "wrong-files", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			raw, err := json.Marshal(v.snapshot)
			if err != nil {
				t.Fatal(err)
			}
			var snap Snapshot
			if err = json.Unmarshal(raw, &snap); err != nil {
				t.Fatal(err)
			}
			current := *v.current
			job := snap.Definitions[current.OriginalAction.Workflow].Jobs[current.OriginalAction.JobID]
			local := ctx
			switch injury {
			case "duplicate-retained-id":
				job.Steps = append(job.Steps, Step{ID: current.OriginalAction.StepID, Protocol: ContainerActionV1})
			case "foreign-leaf":
				current.OriginalAction.StepID = "logical_outer/step_1"
			case "retained-position":
				job.Steps = append([]Step{{ID: "prepended"}}, job.Steps...)
			case "ordinary-command":
				job.Steps[0].Sequence[0].Protocol = ""
			case "wrong-bundle-origin":
				job.Container.Implementation.Bundle.OriginID = randomID()
			case "wrong-files":
				job.Container.Files = []string{"foreign/"}
			case "canceled":
				var cancel context.CancelFunc
				local, cancel = context.WithCancel(ctx)
				cancel()
			}
			snap.Definitions[current.OriginalAction.Workflow].Jobs[current.OriginalAction.JobID] = job
			if got, err := helperSourceMountMetadata(local, &current, v.capture, snap); got != nil || err == nil {
				t.Fatal("unverified pure source/coordinate injury accepted", got, err)
			}
		})
	}
}
