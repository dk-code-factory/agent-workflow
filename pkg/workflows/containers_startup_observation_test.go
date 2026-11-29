package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// This fixture observes actual retained invocation and attempt identities. It
// does not infer the original command from request order or container counts.
type containerStartupEvent struct {
	Phase, Invocation, Attempt, Step string
	Original                         bool
}

type containerStartupObservation struct {
	store  *SQLiteStore
	ctx    context.Context
	phase  string
	mu     sync.Mutex
	events []containerStartupEvent
	errors []string
}

func (o *containerStartupObservation) observe(phase string, labels map[string]string) bool {
	event := containerStartupEvent{Phase: phase, Invocation: labels["agent-workflow.invocation"]}
	var raw []byte
	err := o.store.db.QueryRowContext(o.ctx, "SELECT record FROM invocations WHERE id=?", event.Invocation).Scan(&raw)
	var record runtimeexec.Record
	if err == nil {
		err = json.Unmarshal(raw, &record)
	}
	if err == nil && (record.ID != event.Invocation || record.RunID != labels["agent-workflow.run"] || strconv.FormatInt(record.Generation, 10) != labels["agent-workflow.generation"] || record.Token != labels["agent-workflow.token"] || !strings.HasPrefix(record.LogicalID, "job-container/")) {
		err = fmt.Errorf("fixture invocation ownership mismatch")
	}
	if err == nil {
		event.Attempt = strings.TrimPrefix(record.LogicalID, "job-container/")
		err = o.store.db.QueryRowContext(o.ctx, "SELECT step_id FROM attempts WHERE id=? AND run_id=?", event.Attempt, record.RunID).Scan(&event.Step)
		event.Original = err == nil && event.Step == "first"
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, event)
	if err != nil {
		o.errors = append(o.errors, fmt.Sprintf("%s: %v", phase, err))
	}
	return event.Original
}

func (o *containerStartupObservation) snapshot() struct {
	Events []containerStartupEvent
	Errors []string
	Counts map[string]int
} {
	o.mu.Lock()
	defer o.mu.Unlock()
	counts := map[string]int{}
	for _, event := range o.events {
		counts[event.Phase]++
	}
	return struct {
		Events []containerStartupEvent
		Errors []string
		Counts map[string]int
	}{append([]containerStartupEvent(nil), o.events...), append([]string(nil), o.errors...), counts}
}

func (o *containerStartupObservation) requireOriginal(t *testing.T, attempt string, records []runtimeexec.Record) {
	t.Helper()
	observed := o.snapshot()
	if len(observed.Errors) != 0 {
		t.Fatalf("startup observation failed: %+v", observed)
	}
	var invocation string
	for _, record := range records {
		if record.LogicalID == "job-container/"+attempt {
			if invocation != "" {
				t.Fatalf("original startup used multiple invocation identities: %+v", records)
			}
			invocation = record.ID
		}
	}
	reached := false
	for _, event := range observed.Events {
		if event.Phase == o.phase && event.Original {
			if event.Attempt != attempt || event.Invocation != invocation {
				t.Fatalf("startup phase borrowed another attempt: %+v", observed)
			}
			reached = true
		}
	}
	if attempt == "" || invocation == "" || !reached {
		t.Fatalf("original command did not reach injected %s phase: attempt=%s invocation=%s observations=%+v", o.phase, attempt, invocation, observed)
	}
}

func sharedContainerStartupContinuation(t *testing.T, phase, handler string) (*workflowDocker, *SQLiteStore, *Run) {
	t.Helper()
	e, store, d := containerExecutor(t)
	observation := &containerStartupObservation{store: store, ctx: t.Context(), phase: phase}
	d.startupObservation = observation
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("startup fixture observations: %+v", observation.snapshot())
		}
	})
	d.stallPhase, d.stallRelease, d.stallOnce = phase, make(chan struct{}), true
	if phase == "running" {
		d.startDelayInspections = -1
	}
	defer close(d.stallRelease)
	first := "{id: first, timeout: 1s, run: echo first, continue-on-error: true"
	wantExecs := 1
	if handler != "" {
		first += ", " + handler + ": [{id: recovered, run: echo recovered}]"
		wantExecs++
	}
	writeWorkflow(t, e.WorkspaceDir, "test.yml", "jobs: {build: {container: ubuntu:24.04, steps: ["+first+"}, {id: next, run: echo next}]}}")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, RunRequest{Ref: "workflows/test.yml"})
	if err != nil || run == nil || run.Jobs["build"].Steps["next"].Outputs["stdout"] != "next\n" {
		t.Fatalf("startup failure poisoned continuation: run=%+v err=%v", run, err)
	}
	firstResult := run.Jobs["build"].Steps["first"]
	if handler == "onError" {
		if firstResult.Lifecycle == nil || firstResult.Lifecycle.OriginalClass != "timeout" {
			t.Fatalf("fixture missed startup timeout: %+v", firstResult)
		}
	} else if firstResult.FailureClass != "timeout" {
		t.Fatalf("fixture missed startup timeout: %+v", firstResult)
	}
	if handler != "" {
		if firstResult.Lifecycle == nil {
			t.Fatalf("missing handler lifecycle: %+v", firstResult)
		}
		results := firstResult.Lifecycle.Handlers[handler]
		if len(results) != 1 || results[0].Outputs["stdout"] != "recovered\n" {
			t.Fatalf("handler used an unready parent: %+v", firstResult)
		}
	}
	if len(e.Slots) != 0 {
		t.Fatal("startup recovery leaked capacity")
	}
	records, err := store.Invocations(t.Context(), run.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	d.startupObservation.requireOriginal(t, firstResult.AttemptID, records)
	for _, record := range records {
		if record.State != "cleaned" {
			t.Fatalf("startup recovery left an unresolved invocation: %+v", record)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.creates != 2 || d.executions != wantExecs || len(d.containers) != 0 {
		t.Fatalf("unexpected startup recovery: creates=%d execs=%d retained=%d", d.creates, d.executions, len(d.containers))
	}
	return d, store, run
}

// Replay only fake API operations, using the two actual retained parent labels
// from a completed workflow. A handler arriving before the original create must
// stay ready and cannot consume or inherit the original's running-phase fault.
func TestContainerStartupFaultTracksOriginalInvocation(t *testing.T) {
	d, store, run := sharedContainerStartupContinuation(t, "running", "onError")
	records, err := store.Invocations(t.Context(), run.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var original, handler *runtimeexec.Record
	first := run.Jobs["build"].Steps["first"]
	for i := range records {
		record := &records[i]
		if record.Kind != "container-api" || record.Container == nil {
			continue
		}
		if record.LogicalID == "job-container/"+first.AttemptID {
			original = record
		} else if record.LogicalID == "job-container/"+first.Lifecycle.Handlers["onError"][0].AttemptID {
			handler = record
		}
	}
	if original == nil || handler == nil || original.ID == handler.ID {
		t.Fatalf("missing independent original/handler parent identities: %+v", records)
	}
	d.startupObservation = &containerStartupObservation{store: store, ctx: t.Context(), phase: "running"}
	for _, record := range []*runtimeexec.Record{handler, original} {
		data, err := json.Marshal(map[string]any{"Cmd": []string{"guardian", "__container_idle_v1"}, "Labels": record.Container.Labels})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		d.serve(response, httptest.NewRequest(http.MethodPost, "/containers/create?name="+record.Container.Name, strings.NewReader(string(data))))
		if response.Code != http.StatusOK {
			t.Fatalf("fake create failed: %d %s", response.Code, response.Body.String())
		}
		var created struct {
			ID string `json:"Id"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		d.mu.Lock()
		c := d.containers[created.ID]
		d.mu.Unlock()
		if c == nil {
			t.Fatal("fake create returned no container")
		}
		wantDelay := 0
		if record == original {
			wantDelay = -1
		}
		if c.startDelayInspections != wantDelay {
			t.Fatalf("early handler inherited/consumed original fault: delay=%d want=%d observations=%+v", c.startDelayInspections, wantDelay, d.startupObservation.snapshot())
		}
		d.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/containers/"+created.ID+"/start", nil))
		response = httptest.NewRecorder()
		d.serve(response, httptest.NewRequest(http.MethodGet, "/containers/"+created.ID+"/json", nil))
		var state struct{ State struct{ Running bool } }
		if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil || state.State.Running != (record == handler) {
			t.Fatalf("wrong fake readiness after out-of-order create: %s err=%v", response.Body.String(), err)
		}
		d.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/containers/"+created.ID, nil))
	}
	d.startupObservation.requireOriginal(t, first.AttemptID, records)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.containers) != 0 || d.creates != 4 || d.executions != 2 {
		t.Fatalf("fake phase control leaked or ran commands: creates=%d execs=%d retained=%d", d.creates, d.executions, len(d.containers))
	}
}
