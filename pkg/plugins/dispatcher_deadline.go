package plugins

import (
	"context"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"strconv"
	"time"
)

type dispatcherCallerEndKey struct{}

type dispatcherCallerEnd struct {
	endNS    int64
	deadline time.Time
}

type dispatcherCallerDeadline struct {
	Version int           `json:"version"`
	Clock   string        `json:"clock"`
	EndNS   int64         `json:"end_ns"`
	Scope   DispatchScope `json:"scope"`
}

// WithDispatcherCallerEnd accepts an already-owned local physical end, never a
// new duration. The CLI invoker owns this ephemeral option; requests cannot set it.
func WithDispatcherCallerEnd(ctx context.Context, value string) (context.Context, context.CancelFunc, error) {
	end, err := strconv.ParseInt(value, 10, 64)
	if err != nil || end <= 0 || strconv.FormatInt(end, 10) != value {
		return nil, nil, fmt.Errorf("invalid caller monotonic end")
	}
	// Sample Go first: conversion may shorten the end, never add sample latency.
	now := time.Now()
	tick, err := dispatcherMonotonicNS()
	if err != nil {
		return nil, nil, err
	}
	if end <= tick {
		return nil, nil, context.DeadlineExceeded
	}
	deadline := now.Add(time.Duration(end - tick))
	owned, cancel := context.WithDeadline(ctx, deadline)
	if err := owned.Err(); err != nil {
		cancel()
		return nil, nil, err
	}
	return context.WithValue(owned, dispatcherCallerEndKey{}, dispatcherCallerEnd{endNS: end, deadline: deadline}), cancel, nil
}

func dispatcherDeadline(ctx context.Context, scopes []DispatchScope) (*dispatcherCallerDeadline, error) {
	original, present := ctx.Value(dispatcherCallerEndKey{}).(dispatcherCallerEnd)
	if !present {
		return nil, nil
	} // Default dispatch envelope stays byte-exact.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(scopes) != 1 {
		return nil, fmt.Errorf("caller deadline requires one engine scope")
	}
	if err := scopes[0].Validate(); err != nil {
		return nil, err
	}
	limit, ok := ctx.Deadline()
	if !ok {
		return nil, fmt.Errorf("caller deadline requires physical context deadline")
	}
	end := original.endNS
	// Keep the explicit absolute end when this is our own converted Go bound.
	// Reconstructing it from time.Until would shorten its identity on every
	// capture. A genuinely earlier enclosing context must still win.
	tick, err := dispatcherMonotonicNS()
	if err != nil {
		return nil, err
	}
	remaining := time.Until(limit)
	if remaining <= 0 || end <= tick {
		return nil, context.DeadlineExceeded
	}
	if limit.Before(original.deadline) && remaining < time.Duration(end-tick) {
		end = tick + int64(remaining)
	}
	return &dispatcherCallerDeadline{Version: 1, Clock: "linux-clock-monotonic-v1", EndNS: end, Scope: scopes[0]}, nil
}

// CaptureDispatcherCallerDeadline exposes only the deadline already owned by
// engine ingress, intersected with the exact authenticated dispatcher scope.
// Host JSON cannot install the private opt-in context marker.
func CaptureDispatcherCallerDeadline(ctx context.Context, scope DispatchScope) (*workflows.CallerDeadline, error) {
	d, err := dispatcherDeadline(ctx, []DispatchScope{scope})
	if err != nil || d == nil {
		return nil, err
	}
	return workflows.CaptureCallerDeadline(d.EndNS)
}

// CaptureDispatcherStatusWaitDeadline carries only an existing observation end.
// Historical execution opt-in is unchanged; no default timeout is introduced.
func CaptureDispatcherStatusWaitDeadline(ctx context.Context, scope DispatchScope) (*workflows.CallerDeadline, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if owned, err := CaptureDispatcherCallerDeadline(ctx, scope); err != nil || owned != nil {
		return owned, err
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	end, present := ctx.Deadline()
	if !present {
		return nil, nil
	}
	// Sample raw first so translating Go's remaining allowance can only shorten it.
	tick, err := dispatcherMonotonicNS()
	if err != nil {
		return nil, err
	}
	remaining := time.Until(end)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	return workflows.CaptureCallerDeadline(tick + int64(remaining))
}
