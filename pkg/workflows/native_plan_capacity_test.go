package workflows

import (
	"context"
	"testing"
)

func TestNativeBoundExecutionUsesOneStandardCapacity(t *testing.T) {
	for _, mode := range []string{"run", "prepare", "verify", "resume"} {
		t.Run(mode, func(t *testing.T) {
			for _, variant := range []string{"default", "shared-four", "worker-first", "worker-eight", "worker-three", "separate-worker-slots", "separate-worker-pool", "worker-pool-mismatch", "executor-eight"} {
				t.Run(variant, func(t *testing.T) {
					e, store, engine, boundary, req := boundExecutionFixture(t)
					good := variant == "default" || variant == "shared-four" || variant == "worker-first"
					var id string
					seed := func() {
						run, err := e.Prepare(t.Context(), req)
						if err != nil {
							t.Fatal(err)
						}
						id = run.ID
					}
					if !good && (mode == "verify" || mode == "resume") {
						seed()
					}
					// Every configured nonnil boundary must agree, not merely have the
					// same nominal capacity. Suspended callbacks share the Capacity object.
					switch variant {
					case "default":
					case "shared-four":
						slots := make(chan struct{}, 4)
						pool := &Capacity{Slots: slots}
						e.Slots, e.Capacity, e.Workers.Slots, e.Workers.Capacity = slots, pool, slots, pool
					case "worker-first":
						slots := make(chan struct{}, 4)
						e.Slots, e.Capacity = nil, nil
						e.Workers.Slots, e.Workers.Capacity = slots, &Capacity{Slots: slots}
					case "worker-eight":
						slots := make(chan struct{}, 8)
						e.Workers.Slots, e.Workers.Capacity = slots, &Capacity{Slots: slots}
					case "worker-three":
						slots := make(chan struct{}, 3)
						e.Workers.Slots, e.Workers.Capacity = slots, &Capacity{Slots: slots}
					case "separate-worker-slots":
						e.Slots = make(chan struct{}, 4)
						slots := make(chan struct{}, 4)
						e.Workers.Slots, e.Workers.Capacity = slots, &Capacity{Slots: slots}
					case "separate-worker-pool":
						slots := make(chan struct{}, 4)
						e.Slots, e.Capacity = slots, &Capacity{Slots: slots}
						e.Workers.Slots, e.Workers.Capacity = slots, &Capacity{Slots: slots}
					case "worker-pool-mismatch":
						e.Workers.Slots = make(chan struct{}, 4)
						e.Workers.Capacity = &Capacity{Slots: make(chan struct{}, 4)}
					case "executor-eight":
						e.Capacity = &Capacity{Slots: make(chan struct{}, 8)}
					}
					if good && (mode == "verify" || mode == "resume") {
						seed()
					}
					beforePreflight, beforeSecrets, beforeCommands := engine.preflights.Load(), engine.secretReads.Load(), boundary.calls
					var beforeRuns int
					if err := store.db.QueryRow("SELECT count(*) FROM runs").Scan(&beforeRuns); err != nil {
						t.Fatal(err)
					}
					var err error
					switch mode {
					case "run":
						_, err = e.Run(t.Context(), req)
					case "prepare":
						_, err = e.Prepare(t.Context(), req)
					case "verify":
						err = e.VerifyNativePlan(t.Context(), id)
					case "resume":
						_, err = e.Resume(t.Context(), id, nil, false)
					}
					if good {
						if err != nil {
							t.Fatal("standard shared capacity refused", err)
						}
						if e.Workers.Slots == nil || cap(e.Workers.Slots) != 4 || e.Workers.Capacity == nil || e.Workers.Capacity.Slots != e.Workers.Slots {
							t.Fatal("default worker capacity was not realized as one four-slot boundary")
						}
						if WorkerLimitsWithDefaults(e.Workers.Limits).MaxWorkers != 64 {
							t.Fatal("total-worker bound changed")
						}
					} else {
						if err == nil {
							t.Fatal("incompatible execution boundary admitted")
						}
						var afterRuns int
						if err := store.db.QueryRow("SELECT count(*) FROM runs").Scan(&afterRuns); err != nil {
							t.Fatal(err)
						}
						if afterRuns != beforeRuns || engine.preflights.Load() != beforePreflight || engine.secretReads.Load() != beforeSecrets || boundary.calls != beforeCommands {
							t.Fatal("incompatible capacity crossed an admission/effect boundary")
						}
					}
				})
			}
		})
	}
}

func TestNativeBoundCapacityLeavesOrdinaryWorkerConfigurationUnchanged(t *testing.T) {
	store := retainedAssetStore(t)
	slots := make(chan struct{}, 8)
	pool := &Capacity{Slots: slots}
	manager := &WorkerManager{Store: store, Slots: slots, Capacity: pool, Factory: func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return nil, nil, nil, nil
	}}
	if err := manager.Init(t.Context()); err != nil {
		t.Fatal("ordinary custom capacity was narrowed", err)
	}
	if manager.Slots != slots || manager.Capacity != pool || cap(manager.Slots) != 8 || manager.Limits.MaxWorkers != 64 {
		t.Fatal("ordinary worker configuration changed")
	}
}
