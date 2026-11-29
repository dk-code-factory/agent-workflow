package workflows

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
)

func childUsage(input, output int, cost any) UsageUpdate {
	return UsageUpdate{CounterBasis: ClaudeChildUsageBasis, Provider: "claude-sdk", Model: "claude-sonnet-4-6", SessionID: "original-session", Final: true, Usage: map[string]any{"total": map[string]any{"input_tokens": input, "output_tokens": output, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}, CostUSD: cost}
}

func childUsageIdentity(t *testing.T, s *SQLiteStore, run, id string) UsageIdentity {
	t.Helper()
	identity := UsageIdentity{ID: id, RunID: run, WorkerID: "original-worker", Kind: "worker", Provider: "claude-sdk", Model: "claude-sonnet-4-6", SessionID: "original-session"}
	if err := s.BeginUsage(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	return identity
}

func TestSkillUsageCumulativeResumeAndOldReceiptDoNotDoubleCharge(t *testing.T) {
	s, run := executionStore(t)
	first := childUsageIdentity(t, s, run.ID, "original-turn")
	original := childUsage(80, 15, 0.000465)
	if err := s.ObserveUsage(t.Context(), first, original); err != nil {
		t.Fatal(err)
	}
	resumed, err := OpenSQLite(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	second := childUsageIdentity(t, resumed, run.ID, "continued-turn")
	if err := resumed.ObserveUsage(t.Context(), second, childUsage(96, 18, 0.000558)); err != nil {
		t.Fatal(err)
	}
	// The earlier original receipt can be replayed after a newer process report.
	for range 2 {
		if err := resumed.ObserveUsage(t.Context(), first, original); err != nil {
			t.Fatal(err)
		}
	}
	report, err := resumed.Usage(t.Context(), run.ID)
	if err != nil || !report.Summary.Complete || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 96 || *report.Summary.OutputTokens != 18 || report.Summary.CostUSD == nil || math.Abs(*report.Summary.CostUSD-0.000558) > 1e-12 {
		t.Fatal("cumulative native resume double charged/reset", report, err)
	}
	if *report.Invocations[0].Observations["final"].DeltaCostUSD != 0.000465 || math.Abs(*report.Invocations[1].Observations["final"].DeltaCostUSD-0.000093) > 1e-12 {
		t.Fatal("original invocation deltas changed", report.Invocations)
	}
}

func TestSkillUsageCounterConflictCommitsKnownChargesBeforeReturningFailure(t *testing.T) {
	s, run := executionStore(t)
	identity := childUsageIdentity(t, s, run.ID, "original-turn")
	if err := s.ObserveUsage(t.Context(), identity, childUsage(80, 15, 0.000465)); err != nil {
		t.Fatal(err)
	}
	err := s.ObserveUsage(t.Context(), identity, childUsage(64, 12, 0.000372))
	if !errors.Is(err, ErrUsageCounterConflict) {
		t.Fatal("conflicting decrease did not fail", err)
	}
	reopened, err := OpenSQLite(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	report, err := reopened.Usage(t.Context(), run.ID)
	if err != nil || report.Summary.Complete || report.Summary.CostComplete || report.Summary.KnownCostUSD == nil || *report.Summary.KnownCostUSD != 0.000465 {
		t.Fatal("API error rolled back conflict or known charges", report, err)
	}
	observation := report.Invocations[0].Observations["final"]
	if !observation.CounterReset || observation.InputTokens == nil || *observation.InputTokens != 80 || *observation.DeltaInputTokens != 80 {
		t.Fatal("conflict lowered original highwater", observation)
	}
	var raw []byte
	if err := reopened.db.QueryRow("SELECT record FROM usage_session_counters WHERE origin_id=?", run.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var counter UsageObservation
	if err := json.Unmarshal(raw, &counter); err != nil || *counter.InputTokens != 80 || *counter.CostUSD != 0.000465 || !counter.CounterReset {
		t.Fatal("durable highwater was lowered", counter, err)
	}
}

func TestSkillUsagePartialFloorCannotHideSuppliedTokenReset(t *testing.T) {
	for _, field := range []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens", "missing-output"} {
		t.Run(field, func(t *testing.T) {
			s, run := executionStore(t)
			first := childUsageIdentity(t, s, run.ID, "earlier-turn")
			original := childUsage(96, 18, 0.000558)
			total := original.Usage["total"].(map[string]any)
			total["cache_read_input_tokens"], total["cache_creation_input_tokens"] = 8, 4
			if err := s.ObserveUsage(t.Context(), first, original); err != nil {
				t.Fatal(err)
			}
			later := childUsageIdentity(t, s, run.ID, "later-turn")
			partial := UsageUpdate{Key: "actual-parent", Usage: map[string]any{"input_tokens": 16, "output_tokens": 3, "cache_read_input_tokens": 2, "cache_creation_input_tokens": 1}, Incomplete: true}
			if err := s.ObserveUsage(t.Context(), later, partial); err != nil {
				t.Fatal(err)
			}
			changed := childUsage(96, 18, 0.000558)
			counters := changed.Usage["total"].(map[string]any)
			counters["cache_read_input_tokens"], counters["cache_creation_input_tokens"] = 8, 4
			if field == "missing-output" {
				delete(counters, "output_tokens")
			} else {
				counters[field] = counters[field].(int) - 1
			}
			wantConflict := field != "missing-output"
			if err := s.ObserveUsage(t.Context(), later, changed); wantConflict && !errors.Is(err, ErrUsageCounterConflict) || !wantConflict && err != nil {
				t.Fatal("partial floor hid reset or missing count became a reset", field, err)
			}
			reopened, err := OpenSQLite(s.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			report, err := reopened.Usage(t.Context(), run.ID)
			if err != nil || len(report.Invocations) != 2 || report.Invocations[1].ID != later.ID || report.Summary.Overflow || report.Summary.Complete || report.Summary.CostComplete || report.Summary.CostUSD != nil || report.Summary.KnownCostUSD == nil || *report.Summary.KnownCostUSD != 0.000558 {
				encoded, encodeErr := json.Marshal(report)
				t.Fatal(string(encoded), err, encodeErr)
			}
			if wantConflict && (report.Summary.InputTokens != nil || report.Summary.CachedInputTokens != nil || report.Summary.OutputTokens != nil || report.Summary.CostUSD != nil) || !wantConflict && (report.Summary.InputTokens == nil || *report.Summary.InputTokens != 127 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 21) {
				encoded, encodeErr := json.Marshal(report)
				t.Fatal("reset aggregate became known or nonreset floor changed", string(encoded), encodeErr)
			}
			final := report.Invocations[1].Observations["final"]
			if final.CounterReset != wantConflict || final.Complete || !final.CostIncomplete || final.InputTokens == nil || *final.InputTokens != 127 || final.CachedInputTokens == nil || *final.CachedInputTokens != 10 || final.OutputTokens == nil || *final.OutputTokens != 21 || final.DeltaInputTokens == nil || *final.DeltaInputTokens != 19 || final.DeltaCachedInputTokens == nil || *final.DeltaCachedInputTokens != 2 || final.DeltaOutputTokens == nil || *final.DeltaOutputTokens != 3 {
				encoded, encodeErr := json.Marshal(final)
				t.Fatal("known original floor/delta/conflict did not survive", string(encoded), encodeErr)
			}
			if err := reopened.ObserveUsage(t.Context(), first, original); err != nil {
				t.Fatal("original receipt lost deduplication after conflict", err)
			}
			if err := reopened.ObserveUsage(t.Context(), later, changed); wantConflict && !errors.Is(err, ErrUsageCounterConflict) || !wantConflict && err != nil {
				t.Fatal("conflicting receipt replay changed disposition", err)
			}
			after, err := reopened.Usage(t.Context(), run.ID)
			if err != nil || !reflect.DeepEqual(report, after) {
				t.Fatal("original or conflicting receipt replay changed retained charges", report, after, err)
			}
		})
	}
}

func TestSkillUsageMissingCostRetainsChargesAndLateCompletionFillsThem(t *testing.T) {
	s, run := executionStore(t)
	identity := childUsageIdentity(t, s, run.ID, "original-turn")
	for _, update := range []UsageUpdate{childUsage(80, 15, nil), childUsage(80, 15, 0.000465), childUsage(96, 18, nil)} {
		if err := s.ObserveUsage(t.Context(), identity, update); err != nil {
			t.Fatal(err)
		}
	}
	report, err := s.Usage(t.Context(), run.ID)
	if err != nil || report.Summary.Complete || report.Summary.CostComplete || report.Summary.KnownCostUSD == nil || *report.Summary.KnownCostUSD != 0.000465 {
		t.Fatal("missing cost erased known charges", report, err)
	}
	if err := s.ObserveUsage(t.Context(), identity, childUsage(96, 18, 0.000558)); err != nil {
		t.Fatal(err)
	}
	// Replaying an older incomplete receipt must not undo the later complete
	// accounting or lower the original session's known highwater.
	if err := s.ObserveUsage(t.Context(), identity, childUsage(80, 15, nil)); err != nil {
		t.Fatal(err)
	}
	report, err = s.Usage(t.Context(), run.ID)
	if err != nil || !report.Summary.Complete || !report.Summary.CostComplete || *report.Summary.InputTokens != 96 || *report.Summary.CostUSD != 0.000558 {
		t.Fatal("late original accounting double charged or stayed unknown", report, err)
	}
}

func TestSkillChildPartialReceiptsSurviveRestartAndAreSuperseded(t *testing.T) {
	s, run := executionStore(t)
	plan, ledger, f := childLedgerFixture(t, "selected-child")
	for _, o := range f.Observations {
		if err := ledger.ObserveChild(plan, o); err != nil {
			t.Fatal(err)
		}
	}
	partial, ok := skillChildPartialUsage(plan, ledger)
	if !ok || *tokenValue(partial.Usage["input_tokens"]) != 32 || *tokenValue(partial.Usage["output_tokens"]) != 3 {
		t.Fatal("child messages/result double charged", partial)
	}
	first := UsageIdentity{ID: "original-turn", RunID: run.ID, WorkerID: "original-worker", Kind: "worker", Provider: partial.Provider, Model: partial.Model, SessionID: partial.SessionID}
	if err := s.BeginUsage(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	parent := UsageUpdate{Key: "original-parent", Usage: map[string]any{"input_tokens": 48, "output_tokens": 9}, Incomplete: true}
	for _, u := range []UsageUpdate{parent, partial, partial} {
		if err := s.ObserveUsage(t.Context(), first, u); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := OpenSQLite(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	report, err := reopened.Usage(t.Context(), run.ID)
	if err != nil || report.Summary.Complete || *report.Summary.InputTokens != 80 || *report.Summary.OutputTokens != 12 {
		t.Fatal("original partials were lost or duplicated", report, err)
	}
	complete := childUsage(80, 15, 0.000465)
	complete.SessionID = f.Session
	if err = reopened.ObserveUsage(t.Context(), first, complete); err != nil {
		t.Fatal(err)
	}
	continued := first
	continued.ID = "continued-turn"
	if err = reopened.BeginUsage(t.Context(), continued); err != nil {
		t.Fatal(err)
	}
	next := childUsage(96, 18, 0.000558)
	next.SessionID = f.Session
	if err = reopened.ObserveUsage(t.Context(), continued, next); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = reopened.ObserveUsage(t.Context(), first, partial); err != nil {
			t.Fatal(err)
		}
	}
	if err = reopened.ObserveUsage(t.Context(), first, complete); err != nil {
		t.Fatal(err)
	}
	report, err = reopened.Usage(t.Context(), run.ID)
	if err != nil || !report.Summary.Complete || *report.Summary.InputTokens != 96 || *report.Summary.OutputTokens != 18 || math.Abs(*report.Summary.CostUSD-0.000558) > 1e-12 {
		t.Fatal("late aggregate/old partial reset or doubled original charges", report, err)
	}
}

func TestSkillChildIncompleteAccountingCommitsEveryKnownFloor(t *testing.T) {
	s, run := executionStore(t)
	_, _, f := childLedgerFixture(t, "selected-child")
	var raw map[string]any
	for _, o := range f.Observations {
		if o.Kind == "parent_terminal" {
			raw = childRaw(o)
		}
	}
	childObject(raw["usage"])["input_tokens"] = 100
	delete(childObject(childObject(raw["modelUsage"])["claude-sonnet-4-6"]), "outputTokens")
	childObject(raw["modelUsage"])["unexpected-model"] = nil
	delete(raw, "total_cost_usd")
	update, problem := SkillChildUsage(raw)
	if problem == nil || !update.Incomplete {
		t.Fatal("conflicting receipt completed", update, problem)
	}
	identity := UsageIdentity{ID: "original-turn", RunID: run.ID, WorkerID: "original-worker", Kind: "worker", Provider: update.Provider, Model: update.Model, SessionID: update.SessionID}
	if err := s.BeginUsage(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveUsage(t.Context(), identity, update); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLite(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	report, err := reopened.Usage(t.Context(), run.ID)
	if err != nil || report.Summary.Complete || report.Summary.CostComplete || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 100 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 9 || report.Summary.KnownCostUSD == nil || math.Abs(*report.Summary.KnownCostUSD-0.000465) > 1e-12 {
		t.Fatal("incomplete accounting discarded known floors after reopen", report, err)
	}
}

func TestSkillIncompleteAggregateCannotLowerRetainedInvocationFloor(t *testing.T) {
	for _, continued := range []bool{false, true} {
		t.Run(fmt.Sprint(continued), func(t *testing.T) {
			s, run := executionStore(t)
			baselineInput, baselineOutput := 0, 0
			if continued {
				first := childUsageIdentity(t, s, run.ID, "earlier-turn")
				if err := s.ObserveUsage(t.Context(), first, childUsage(80, 15, 0.000465)); err != nil {
					t.Fatal(err)
				}
				baselineInput, baselineOutput = 80, 15
			}
			identity := childUsageIdentity(t, s, run.ID, "original-turn")
			parent := UsageUpdate{Key: "parent", Usage: map[string]any{"input_tokens": 48, "output_tokens": 9}, Incomplete: true}
			child := UsageUpdate{Key: "skill-child-partial:original", Usage: map[string]any{"input_tokens": 32, "output_tokens": 3}, Incomplete: true}
			for _, u := range []UsageUpdate{parent, child} {
				if err := s.ObserveUsage(t.Context(), identity, u); err != nil {
					t.Fatal(err)
				}
			}
			malformed := childUsage(baselineInput+80, baselineOutput+9, nil)
			malformed.Incomplete = true
			if err := s.ObserveUsage(t.Context(), identity, malformed); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenSQLite(s.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			assert := func(complete bool, input, output int) {
				t.Helper()
				r, e := reopened.Usage(t.Context(), run.ID)
				if e != nil || r.Summary.Complete != complete || r.Summary.InputTokens == nil || *r.Summary.InputTokens != int64(input) || r.Summary.OutputTokens == nil || *r.Summary.OutputTokens != int64(output) {
					t.Fatal("retained usage floor lost/doubled", r, e)
				}
				for _, inv := range r.Invocations {
					if inv.ID == identity.ID {
						o := inv.Observations["final"]
						want := int64(output - baselineOutput)
						if o.DeltaOutputTokens == nil || *o.DeltaOutputTokens != want || o.DeltaInputTokens == nil || *o.DeltaInputTokens != 80 {
							t.Fatal("original invocation delta borrowed baseline", o, want)
						}
					}
				}
				if continued && (r.Summary.KnownCostUSD == nil || *r.Summary.KnownCostUSD < 0.000465) {
					t.Fatal("known earlier cost subtotal erased", r.Summary)
				}
			}
			assert(false, baselineInput+80, baselineOutput+12)
			if err = reopened.ObserveUsage(t.Context(), identity, malformed); err != nil {
				t.Fatal(err)
			}
			assert(false, baselineInput+80, baselineOutput+12)
			cost := 0.000465
			if continued {
				cost *= 2
			}
			final := childUsage(baselineInput+80, baselineOutput+15, cost)
			if err = reopened.ObserveUsage(t.Context(), identity, final); err != nil {
				t.Fatal(err)
			}
			assert(true, baselineInput+80, baselineOutput+15)
			for _, u := range []UsageUpdate{malformed, child, parent} {
				if err = reopened.ObserveUsage(t.Context(), identity, u); err != nil {
					t.Fatal(err)
				}
			}
			assert(true, baselineInput+80, baselineOutput+15)
		})
	}
}
