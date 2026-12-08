//go:build linux

package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestDispatcherCallerDeadlineExactEndAcrossInvocationsAndCaptures(t *testing.T) {
	tick, err := dispatcherMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	end := tick + int64(10*time.Second)
	scope := deadlineTestScope(t)
	for invocation := 0; invocation < 3; invocation++ {
		ctx, cancel, err := WithDispatcherCallerEnd(context.Background(), strconv.FormatInt(end, 10))
		if err != nil {
			t.Fatal(err)
		}
		for capture := 0; capture < 8; capture++ {
			value, err := dispatcherDeadline(ctx, []DispatchScope{scope})
			if err != nil || value == nil || value.EndNS != end {
				cancel()
				t.Fatalf("invocation %d capture %d changed original end %d: %+v %v", invocation, capture, end, value, err)
			}
			// The public Python envelope and engine bridge must retain the same
			// integer, rather than just similar remaining durations.
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			var decoded dispatcherCallerDeadline
			if err = json.Unmarshal(raw, &decoded); err != nil || decoded.EndNS != end || decoded.Scope != scope {
				t.Fatal(decoded, err)
			}
			owned, err := CaptureDispatcherCallerDeadline(ctx, scope)
			if err != nil || owned.EndNS != end {
				t.Fatal(owned, err)
			}
		}
		cancel()
	}
}

func TestDispatcherCallerDeadlineEarlierParentsStillWin(t *testing.T) {
	tick, err := dispatcherMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	end := tick + int64(10*time.Second)
	scope := deadlineTestScope(t)
	for _, inherited := range []bool{true, false} {
		t.Run(strconv.FormatBool(inherited), func(t *testing.T) {
			parent := context.Background()
			var stop context.CancelFunc
			if inherited {
				parent, stop = context.WithTimeout(parent, time.Second)
				defer stop()
			}
			ctx, cancel, err := WithDispatcherCallerEnd(parent, strconv.FormatInt(end, 10))
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			if !inherited {
				ctx, stop = context.WithTimeout(ctx, time.Second)
				defer stop()
			}
			before, err := dispatcherMonotonicNS()
			if err != nil {
				t.Fatal(err)
			}
			value, err := dispatcherDeadline(ctx, []DispatchScope{scope})
			if err != nil || value == nil || value.EndNS >= end || value.EndNS-before > int64(time.Second) {
				t.Fatal(value, err)
			}
			stop()
			if _, err = dispatcherDeadline(ctx, []DispatchScope{scope}); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

func TestDispatcherCallerDeadlineExactCarrierKeepsRefusals(t *testing.T) {
	tick, err := dispatcherMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel, err := WithDispatcherCallerEnd(context.Background(), strconv.FormatInt(tick+int64(time.Second), 10))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	scope := deadlineTestScope(t)
	for _, scopes := range [][]DispatchScope{nil, {scope, scope}, {{Version: 1}}} {
		if _, err = dispatcherDeadline(ctx, scopes); err == nil {
			t.Fatal("invalid authenticated scope admitted")
		}
	}
	if _, err = dispatcherDeadline(context.WithoutCancel(ctx), []DispatchScope{scope}); err == nil {
		t.Fatal("marker without a physical deadline admitted")
	}
	expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer stop()
	if _, err = dispatcherDeadline(expired, []DispatchScope{scope}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	cancel()
	if _, err = dispatcherDeadline(ctx, []DispatchScope{scope}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
