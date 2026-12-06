package workflows

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func singleSlotBoundFixture(t *testing.T) (*Executor, *SQLiteStore, *envelopeExecutionEngine, *boundCommandBoundary, RunRequest) {
	t.Helper()
	e, store, _, boundary, req := boundExecutionFixture(t)
	record := req.NativePlan.Capture.Record()
	record.Selection.Envelope = &NativePlanEnvelope{Version: 1, CapacityProfile: "single-slot-v1", BoundaryIdentity: boundary.NativePlanBoundaryIdentity()}
	capture, err := CaptureNativePlan(t.Context(), record.Sources, record.Selection)
	if err != nil {
		t.Fatal(err)
	}
	engine := &envelopeExecutionEngine{boundExecutionEngine: boundExecutionEngine{source: capture.Record().Identity}}
	req.NativePlan = &NativePlanExecution{ExpectedIdentity: engine.source, Entry: req.Ref, Capture: capture, Engine: json.RawMessage(`{"fixture":"actual-boundary"}`)}
	e.Agents = engine
	e.MaxParallel = 1
	return e, store, engine, boundary, req
}

func TestNativeSingleSlotCaptureKeepsHistoricalEnvelopeBytes(t *testing.T) {
	original := &NativePlanEnvelope{Version: 1}
	raw, err := json.Marshal(original)
	if err != nil || string(raw) != `{"version":1}` {
		t.Fatal(string(raw), err)
	}
	for _, profile := range []string{"", "single-slot-v1", "four", "1", "single-slot-v2", "${{ inputs.capacity }}"} {
		t.Run(profile, func(t *testing.T) {
			e, _, _, _, req := singleSlotBoundFixture(t)
			record := req.NativePlan.Capture.Record()
			record.Selection.Envelope.CapacityProfile = profile
			c, err := CaptureNativePlan(t.Context(), record.Sources, record.Selection)
			good := profile == "" || profile == "single-slot-v1"
			if (err == nil) != good {
				t.Fatal("unsupported capacity profile admitted", err)
			}
			if !good {
				return
			}
			expected := 4
			if profile != "" {
				expected = 1
			}
			got, err := c.ExecutionCapacity()
			if got != expected || err != nil {
				t.Fatal(got, err)
			}
			if profile == "" && c.Record().Identity == req.NativePlan.Capture.Record().Identity {
				t.Fatal("captured profile missing from identity")
			}
			if e.Workers.Slots != nil || e.Capacity != nil {
				t.Fatal("cold capture realized capacity")
			}
		})
	}
}

func TestNativeSingleSlotBoundCapacityAtEveryBoundary(t *testing.T) {
	for _, mode := range []string{"run", "prepare", "verify", "resume"} {
		for _, variant := range []string{"default", "shared-one", "worker-first", "explicit-four", "parallel-four", "different-slots", "different-pools", "worker-pool-mismatch", "custom-limits"} {
			t.Run(mode+"/"+variant, func(t *testing.T) {
				e, store, engine, boundary, req := singleSlotBoundFixture(t)
				good := variant == "default" || variant == "shared-one" || variant == "worker-first"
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
				switch variant {
				case "default":
					e.MaxParallel = 0
				case "shared-one":
					slots := make(chan struct{}, 1)
					pool := &Capacity{Slots: slots}
					e.Slots, e.Capacity, e.Workers.Slots, e.Workers.Capacity = slots, pool, slots, pool
				case "worker-first":
					slots := make(chan struct{}, 1)
					e.Slots, e.Capacity = nil, nil
					e.Workers.Slots, e.Workers.Capacity = slots, &Capacity{Slots: slots}
				case "explicit-four":
					slots := make(chan struct{}, 4)
					pool := &Capacity{Slots: slots}
					e.Slots, e.Capacity, e.Workers.Slots, e.Workers.Capacity = slots, pool, slots, pool
				case "parallel-four":
					e.MaxParallel = 4
				case "different-slots":
					e.Slots = make(chan struct{}, 1)
					e.Workers.Slots = make(chan struct{}, 1)
				case "different-pools":
					slots := make(chan struct{}, 1)
					e.Slots, e.Capacity = slots, &Capacity{Slots: slots}
					e.Workers.Slots, e.Workers.Capacity = slots, &Capacity{Slots: slots}
				case "worker-pool-mismatch":
					e.Workers.Slots = make(chan struct{}, 1)
					e.Workers.Capacity = &Capacity{Slots: make(chan struct{}, 1)}
				case "custom-limits":
					e.Workers.Limits.MaxWorkers = 2
				}
				if good && (mode == "verify" || mode == "resume") {
					seed()
				}
				slots, pool, workerSlots, workerPool := e.Slots, e.Capacity, e.Workers.Slots, e.Workers.Capacity
				preflight, secrets, commands := engine.preflights.Load(), engine.secretReads.Load(), boundary.calls
				var before int
				if err := store.db.QueryRow("SELECT count(*) FROM runs").Scan(&before); err != nil {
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
						t.Fatal("captured single capacity refused", err)
					}
					if e.Workers.Slots == nil || cap(e.Workers.Slots) != 1 || e.Workers.Capacity == nil || e.Workers.Capacity.Slots != e.Workers.Slots {
						t.Fatal("single shared capacity not realized")
					}
					if WorkerLimitsWithDefaults(e.Workers.Limits).MaxWorkers != 64 {
						t.Fatal("worker policy narrowed")
					}
					if id != "" {
						_, snap, err := store.Load(t.Context(), id)
						if err != nil || snap.Parallel != 1 {
							t.Fatal("retained capacity changed", snap.Parallel, err)
						}
					}
				} else {
					if err == nil {
						t.Fatal("incompatible capacity admitted")
					}
					var after int
					if err := store.db.QueryRow("SELECT count(*) FROM runs").Scan(&after); err != nil {
						t.Fatal(err)
					}
					if before != after || engine.preflights.Load() != preflight || engine.secretReads.Load() != secrets || boundary.calls != commands {
						t.Fatal("capacity refusal crossed effect boundary")
					}
					if e.Slots != slots || e.Capacity != pool || e.Workers.Slots != workerSlots || e.Workers.Capacity != workerPool {
						t.Fatal("capacity refusal mutated ambient pool")
					}
				}
			})
		}
	}
}

func TestNativeSingleSlotCanceledAdmissionHasNoEffects(t *testing.T) {
	e, store, engine, boundary, req := singleSlotBoundFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.Run(ctx, req); err == nil {
		t.Fatal("canceled admission succeeded")
	}
	var runs int
	if err := store.db.QueryRow("SELECT count(*) FROM runs").Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || engine.preflights.Load() != 0 || engine.secretReads.Load() != 0 || boundary.calls != 0 {
		t.Fatal("canceled admission crossed effect boundary")
	}
}

func TestNativeSingleSlotCannotReplaceHistoricalCapture(t *testing.T) {
	e, _, _, _, req := boundExecutionFixture(t)
	e.MaxParallel = 1
	e.Workers.Slots = make(chan struct{}, 1)
	_, err := e.Run(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), "unsupported_native_plan_execution_envelope") {
		t.Fatal("historical capture silently adopted single pool", err)
	}
}

func TestNativeSingleSlotRetainedSnapshotRejectsCapacityReplacement(t *testing.T) {
	for _, mode := range []string{"verify", "resume"} {
		t.Run(mode, func(t *testing.T) {
			e, store, engine, boundary, req := singleSlotBoundFixture(t)
			run, err := e.Prepare(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			_, snap, err := store.Load(t.Context(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			snap.Parallel = 4
			raw, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.db.ExecContext(t.Context(), "UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID); err != nil {
				t.Fatal(err)
			}
			preflight, secrets, commands := engine.preflights.Load(), engine.secretReads.Load(), boundary.calls
			if mode == "verify" {
				err = e.VerifyNativePlan(t.Context(), run.ID)
			} else {
				_, err = e.Resume(t.Context(), run.ID, nil, false)
			}
			if err == nil {
				t.Fatal("retained capacity replacement admitted")
			}
			if engine.preflights.Load() != preflight || engine.secretReads.Load() != secrets || boundary.calls != commands {
				t.Fatal("retained replacement crossed effect boundary")
			}
		})
	}
}

func TestNativeSingleSlotRealizedPoolUsesExistingSuspensionBarrier(t *testing.T) {
	e, _, _, _, req := singleSlotBoundFixture(t)
	if err := e.realizeNativePlanCapacity(req.NativePlan.Capture); err != nil {
		t.Fatal(err)
	}
	if e.Capacity != e.Workers.Capacity || e.Slots != e.Workers.Slots || e.Capacity.Slots != e.Slots {
		t.Fatal("shared capacity identity differs")
	}
	parent, err := e.Capacity.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if extra, ok := e.Workers.Capacity.TryAcquire(); ok {
		extra.Release()
		t.Fatal("single runnable slot expanded")
	}
	if err := parent.Suspend(); err != nil {
		t.Fatal(err)
	}
	child, err := e.Workers.Capacity.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := parent.Reacquire(ctx); err == nil {
		t.Fatal("canceled reacquisition admitted")
	}
	child.Release()
	parent.Release()
	if e.Capacity.Suspended() != 0 || len(e.Slots) != 0 {
		t.Fatal("original suspension/cancel leaked capacity")
	}
	lease, ok := e.Capacity.TryAcquire()
	if !ok {
		t.Fatal("capacity unavailable after cleanup")
	}
	lease.Release()
}
