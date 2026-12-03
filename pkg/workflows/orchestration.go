package workflows

import "context"

// Ordinary jobs and structural branches share an orchestration allowance,
// independent of execution leases. Splitting (rather than acquiring) it lets a
// parent wait for children without retaining a permit they need to make progress.
// A single-child window runs inline; only branching creates goroutines. Thus an
// ordinary orchestration tree has at most 32 live leaves and 31 waiting forks.
// Dynamic iteration retains its separately admitted item-concurrency bound.
const orchestrationWindow = 32

type orchestrationAllowanceKey struct{}

func orchestrationAllowance(ctx context.Context) int {
	if allowance, ok := ctx.Value(orchestrationAllowanceKey{}).(int); ok && allowance > 0 {
		return allowance
	}
	return orchestrationWindow
}

func orchestrationChildren(ctx context.Context, count int) (int, context.Context) {
	allowance := orchestrationAllowance(ctx)
	window := min(count, allowance)
	if window <= 0 {
		return 0, ctx
	}
	return window, context.WithValue(ctx, orchestrationAllowanceKey{}, allowance/window)
}

// The optional internal observer exposes scheduler boundaries to deterministic
// tests. Observations supply no admission decisions. Calls can overlap across child
// schedulers, so an observer must be concurrency-safe and return promptly.
// A snapshot observation follows creation of a private branch context (excluding
// shared preflight validation). A wait observation follows the admission pass,
// before receiving a completion; active includes all admitted, uncollected work.
type orchestrationObserverKey struct{}

type orchestrationObservation struct {
	phase, kind   string
	width, active int
}

func observeOrchestration(ctx context.Context, observation orchestrationObservation) {
	if observe, ok := ctx.Value(orchestrationObserverKey{}).(func(orchestrationObservation)); ok {
		observe(observation)
	}
}
