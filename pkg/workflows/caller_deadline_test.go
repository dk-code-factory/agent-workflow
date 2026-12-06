//go:build linux

package workflows

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestOriginalCallerDeadlineRetainedBudgetNeverAddsTime(t *testing.T) {
	tick, err := helperMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	d, err := CaptureCallerDeadline(tick + int64(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, parent := range []context.Context{t.Context(), func() context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		t.Cleanup(cancel)
		return ctx
	}()} {
		limit, limited := parent.Deadline()
		ctx, cancel, err := WithOriginalCallerDeadline(parent, d)
		if err != nil {
			t.Fatal(err)
		}
		actual, _ := ctx.Deadline()
		if limited && actual.After(limit) {
			t.Fatal("parent cancellation cap extended")
		}
		if !reflect.DeepEqual(originalCallerDeadline(ctx), d) {
			t.Fatal("retained budget changed")
		}
		value := originalCallerDeadline(ctx)
		value.EndNS++
		if !reflect.DeepEqual(originalCallerDeadline(ctx), d) {
			t.Fatal("retained budget escaped by reference")
		}
		cancel()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal(ctx.Err())
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := WithOriginalCallerDeadline(canceled, d); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled caller acquired authority", err)
	}
	for _, kind := range []string{"expired", "version", "clock", "boot"} {
		changed := *d
		switch kind {
		case "expired":
			changed.EndNS = 1
		case "version":
			changed.Version++
		case "clock":
			changed.Clock = "wall"
		case "boot":
			changed.BootID = "foreign"
		}
		if _, _, err := WithOriginalCallerDeadline(t.Context(), &changed); err == nil {
			t.Fatal("accepted invalid budget", kind)
		}
	}
	legacy := context.Background()
	same, cancel, err := WithOriginalCallerDeadline(legacy, nil)
	if err != nil || same != legacy {
		t.Fatal("legacy context changed", err)
	}
	cancel()
	if originalCallerDeadline(same) != nil {
		t.Fatal("legacy budget invented")
	}
}
