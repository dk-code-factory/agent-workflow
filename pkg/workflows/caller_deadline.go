package workflows

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

// CallerDeadline is the original, opt-in local caller budget. It is retained
// with the admitted closure, never reconstructed from a duration on recovery.
// A monotonic end is meaningful only on the Linux boot which captured it.
type CallerDeadline struct {
	Version int    `json:"version"`
	Clock   string `json:"clock"`
	EndNS   int64  `json:"end_ns"`
	BootID  string `json:"boot_id"`
}
type originalCallerDeadlineKey struct{}

func callerBootID() (string, error) {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("caller deadline boot identity unavailable: %w", err)
	}
	id := strings.TrimSpace(string(raw))
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' || strings.Trim(id, "0123456789abcdef-") != "" {
		return "", fmt.Errorf("invalid caller deadline boot identity")
	}
	return id, nil
}

// CaptureCallerDeadline accepts an existing raw end from engine-owned ingress.
func CaptureCallerDeadline(end int64) (*CallerDeadline, error) {
	boot, err := callerBootID()
	if err != nil {
		return nil, err
	}
	d := &CallerDeadline{Version: 1, Clock: "linux-clock-monotonic-v1", EndNS: end, BootID: boot}
	ctx, cancel, err := WithOriginalCallerDeadline(context.Background(), d)
	if err != nil {
		return nil, err
	}
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return d, nil
}

// WithOriginalCallerDeadline intersects a retained budget with the current
// owner context. Reboot, invalid and expired budgets refuse execution. Absence
// preserves historical controller timeout behavior.
func WithOriginalCallerDeadline(ctx context.Context, d *CallerDeadline) (context.Context, context.CancelFunc, error) {
	if d == nil {
		return ctx, func() {}, nil
	}
	boot, err := callerBootID()
	if err != nil {
		return nil, nil, err
	}
	if d.Version != 1 || d.Clock != "linux-clock-monotonic-v1" || d.EndNS <= 0 || d.BootID != boot {
		return nil, nil, fmt.Errorf("invalid or foreign-boot original caller deadline")
	}
	// Sample Go first so translating the raw end can only shorten its allowance.
	now := time.Now()
	tick, err := helperMonotonicNS()
	if err != nil {
		return nil, nil, err
	}
	if d.EndNS <= tick {
		return nil, nil, context.DeadlineExceeded
	}
	bounded, cancel := context.WithDeadline(ctx, now.Add(time.Duration(d.EndNS-tick)))
	if err := bounded.Err(); err != nil {
		cancel()
		return nil, nil, err
	}
	copy := *d
	return context.WithValue(bounded, originalCallerDeadlineKey{}, &copy), cancel, nil
}

func originalCallerDeadline(ctx context.Context) *CallerDeadline {
	d, _ := ctx.Value(originalCallerDeadlineKey{}).(*CallerDeadline)
	if d == nil {
		return nil
	}
	copy := *d
	return &copy
}
