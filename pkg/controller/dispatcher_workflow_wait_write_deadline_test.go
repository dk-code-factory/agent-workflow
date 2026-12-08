//go:build linux

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type waitDeadlineWriter struct {
	*httptest.ResponseRecorder
	calls  int
	end    time.Time
	err    error
	during func()
}

func (w *waitDeadlineWriter) SetWriteDeadline(end time.Time) error {
	w.calls++
	w.end = end
	if w.during != nil {
		w.during()
	}
	return w.err
}

func TestWorkflowWaitWriteDeadlineUsesExactExistingEnd(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, earlier := range []bool{false, true} {
		t.Run(map[bool]string{false: "original", true: "earlier-parent"}[earlier], func(t *testing.T) {
			ctx := parent
			if earlier {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(parent, time.Second)
				defer stop()
			}
			end, _ := ctx.Deadline()
			w := &waitDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			if err := bindWorkflowWaitWriteDeadline(w, ctx); err != nil || w.calls != 1 || w.end != end {
				t.Fatal("response changed original end", w.calls, w.end, end, err)
			}
			if after, _ := ctx.Deadline(); after != end || ctx.Err() != nil {
				t.Fatal("response renewed/canceled execution", after, end, ctx.Err())
			}
		})
	}
}

func TestWorkflowWaitWriteDeadlineRefusesUnavailableBoundOrWriter(t *testing.T) {
	for _, injury := range []string{"missing", "canceled", "expired", "unsupported", "writer-error", "canceled-during-set"} {
		t.Run(injury, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			w := &waitDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			var target http.ResponseWriter = w
			var wanted error
			switch injury {
			case "missing":
				ctx = context.Background()
			case "canceled":
				cancel()
				wanted = context.Canceled
			case "expired":
				var stop context.CancelFunc
				ctx, stop = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				defer stop()
				wanted = context.DeadlineExceeded
			case "unsupported":
				target = httptest.NewRecorder()
				wanted = http.ErrNotSupported
			case "writer-error":
				wanted = errors.New("original-writer-refused")
				w.err = wanted
			case "canceled-during-set":
				w.during = cancel
				wanted = context.Canceled
			}
			err := bindWorkflowWaitWriteDeadline(target, ctx)
			if err == nil || wanted != nil && !errors.Is(err, wanted) {
				t.Fatal("invalid response boundary accepted", err, wanted)
			}
			if (injury == "missing" || injury == "canceled" || injury == "expired") && w.calls != 0 {
				t.Fatal("invalid original context reached writer", w.calls)
			}
		})
	}
}

func TestWorkflowWaitWriteDeadlineInvalidCarrierCannotReachWriter(t *testing.T) {
	workspace := t.TempDir()
	intent := dispatcherHTTPIntent(t, workspace)
	workflow := plugins.DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("a", 64), ExpectedPureIdentity: strings.Repeat("b", 64)}
	read := plugins.DispatchWorkflowRead{Workflow: workflow, RunID: strings.Repeat("c", 32)}
	body, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	ctx := callerContext(t, callerEnd(t, 5*time.Second))
	deadline, err := plugins.CaptureDispatcherCallerDeadline(ctx, intent.Scope)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Executor: &workflows.Executor{WorkspaceDir: workspace}}
	for _, injury := range []string{"missing", "duplicate", "foreign-scope", "foreign-boot", "expired", "nil", "unknown", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			control := callerDeadlineTransport{Scope: intent.Scope}
			copy := *deadline
			control.Deadline = &copy
			switch injury {
			case "foreign-scope":
				control.Scope.RequestID = "foreign"
			case "foreign-boot":
				control.Deadline.BootID = strings.Repeat("0", 36)
			case "expired":
				control.Deadline.EndNS = 1
			case "nil":
				control.Deadline = nil
			}
			raw, err := json.Marshal(control)
			if err != nil {
				t.Fatal(err)
			}
			if injury == "unknown" {
				raw = append(raw[:len(raw)-1], []byte(`,"extra_allowance":1}`)...)
			}
			r := httptest.NewRequest("POST", "/dispatcher/wait-workflow-status", bytes.NewReader(body))
			if injury != "missing" {
				r.Header.Set(callerDeadlineHeader, string(raw))
			}
			if injury == "duplicate" {
				r.Header.Add(callerDeadlineHeader, string(raw))
			}
			if injury == "canceled" {
				c, stop := context.WithCancel(r.Context())
				stop()
				r = r.WithContext(c)
			}
			w := &waitDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			s.handle(w, r)
			if w.Code != 409 || w.calls != 0 {
				t.Fatal("invalid original carrier reached writer/proof", w.Code, w.calls, w.Body.String())
			}
		})
	}
}

func TestWorkflowWaitWriteDeadlineOnlyWaitRouteAndFailsClosed(t *testing.T) {
	workspace := t.TempDir()
	intent := dispatcherHTTPIntent(t, workspace)
	workflow := plugins.DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("a", 64), ExpectedPureIdentity: strings.Repeat("b", 64)}
	read := plugins.DispatchWorkflowRead{Workflow: workflow, RunID: strings.Repeat("c", 32)}
	body, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	ctx := callerContext(t, callerEnd(t, 5*time.Second))
	deadline, err := plugins.CaptureDispatcherCallerDeadline(ctx, intent.Scope)
	if err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(callerDeadlineTransport{Scope: intent.Scope, Deadline: deadline})
	if err != nil {
		t.Fatal(err)
	}
	store, err := workflows.OpenSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Server{Store: store, Executor: &workflows.Executor{WorkspaceDir: workspace}}
	for _, path := range []string{"/dispatcher/workflow-status", "/dispatcher/read-workflow-result", "/dispatcher/read-workflow-gates"} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequest("POST", path, bytes.NewReader(body))
			r.Header.Set(callerDeadlineHeader, string(header))
			w := &waitDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			s.handle(w, r)
			if w.calls != 0 || w.Code != 409 {
				t.Fatal("ordinary route changed response policy", w.calls, w.Code, w.Body.String())
			}
		})
	}
	// No store is supplied: an unsupported writer must refuse before any full
	// source/read inspection can reach it. The valid carrier alone grants no read.
	s.Store = nil
	r := httptest.NewRequest("POST", "/dispatcher/wait-workflow-status", bytes.NewReader(body))
	r.Header.Set(callerDeadlineHeader, string(header))
	w := httptest.NewRecorder()
	s.handle(w, r)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "workflow wait response deadline") {
		t.Fatal("unsupported writer did not fail closed before proof", w.Code, w.Body.String())
	}
}
