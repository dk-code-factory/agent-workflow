//go:build !linux

package controller

import (
	"context"
	"errors"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Build-only on a Linux qualification host. The ordinary platform runner also
// executes it: existing bounded reads must not acquire a Linux-only prerequisite.
func TestDispatcherWorkflowReadNonLinuxHTTPCompatibility(t *testing.T) {
	calls := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(callerDeadlineHeader) != "" {
			t.Error("non-Linux read acquired monotonic carrier")
		}
		calls <- struct{}{}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	defer transport.CloseIdleConnections()
	client := &Client{HTTP: &http.Client{Transport: transport}}
	scope := plugins.DispatchScope{Version: 1, RequestID: "original-observation", RequestDigest: strings.Repeat("1", 64), Skill: "compatibility", Workspace: t.TempDir(), OriginalRoot: t.TempDir(), OriginalDigest: strings.Repeat("2", 64), HostDigest: strings.Repeat("3", 64)}
	if err := scope.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, endpoint := range []string{"/dispatcher/lookup-workflow", "/dispatcher/workflow-status", "/dispatcher/read-workflow-result", "/dispatcher/read-workflow-gates"} {
		if err := client.callDispatcherWorkflowRead(ctx, endpoint, nil, &map[string]any{}, scope); err != nil {
			t.Fatal("historical bounded HTTP read changed", err)
		}
		<-calls
	}
	stopped, stop := context.WithCancel(ctx)
	stop()
	if err := client.callDispatcherWorkflowRead(stopped, "/dispatcher/lookup-workflow", nil, nil, scope); !errors.Is(err, context.Canceled) {
		t.Fatal("historical cancellation changed", err)
	}
}
