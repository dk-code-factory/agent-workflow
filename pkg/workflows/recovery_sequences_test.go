package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

const recoverySequenceSource = `jobs:
  mutation:
    steps: [{id: write, uses: action/capture, with: {value: mutation}}]
  review:
    needs: mutation
    steps:
      - {id: question, uses: input/wait, with: {prompt: approve, evidence-id: sequence-evidence}}
      - {id: after, uses: action/capture, with: {value: after}}
`

// The model uses only fixture facts and operations. It deliberately does not
// call production arbitration, recovery, fingerprint, or transition helpers.
// A completed receipt permits reuse, never a second mutation dispatch.
type recoverySequenceModel struct {
	status, gate               string
	generation, gateGeneration int64
	completed, proof, cleanup  bool
	paused, canceled, intent   bool
	answered, after            bool
	recoverable                bool
	requested                  bool
	history, reconciliations   int
}

func recoverySequenceInitial(boundary string) recoverySequenceModel {
	m := recoverySequenceModel{status: "waiting", gate: "pending", generation: 1, gateGeneration: 1, completed: true, history: 1}
	switch boundary {
	case "effect":
		m.status, m.gate, m.completed, m.history = "needs_attention", "", false, 0
		m.gateGeneration = 0
	case "checkpoint":
		m.status, m.gate, m.history, m.recoverable = "running", "", 0, true
		m.gateGeneration = 0
	case "accepted":
		m.status, m.gate, m.answered, m.intent, m.history, m.recoverable = "canceled", "accepted", true, true, 2, true
	case "consumed":
		m.status, m.gate, m.answered, m.history, m.recoverable = "canceled", "consumed", true, 3, true
		m.generation = 2
	case "gate":
	default:
		panic("unknown sequence boundary: " + boundary)
	}
	return m
}

// apply returns whether an operation must be rejected. Answer conflicts and
// uncertain mutation denials also check error identity. Stale-owner probes
// require a non-nil error.
func (m *recoverySequenceModel) apply(op string) bool {
	switch op {
	case "reopen", "recover", "owner-loss":
		if op == "owner-loss" {
			m.status, m.recoverable = "running", true
		}
		if m.status == "running" {
			m.status = "needs_attention"
		}
		if m.recoverable && (m.status == "needs_attention" || m.status == "canceled") && m.gate != "" && !m.cleanup && !m.canceled {
			m.status = "waiting"
			if m.paused {
				m.status = "interrupted"
			}
			m.intent = m.answered
			m.recoverable = false
		}
	case "proof":
		m.proof = true
	case "bad-proof":
		m.proof = false
	case "stale":
	case "answer":
		if m.gate != "pending" || m.canceled {
			return true
		}
		m.gate, m.answered, m.intent = "accepted", true, true
		m.history++
	case "pause":
		m.paused, m.status = true, "interrupted"
	case "cancel":
		m.canceled, m.intent = true, false
		if m.gate == "pending" || m.gate == "accepted" {
			m.gate = "canceled"
			m.history++
		}
		m.status = "canceled"
	case "cleanup":
		m.cleanup = true
	case "clean":
		m.cleanup = false
	case "request":
		if m.requested {
			return false
		}
		if m.cleanup || m.canceled {
			return true
		}
		m.requested = true
		m.status, m.paused, m.intent = "queued", false, false
		m.generation++
	case "queue":
		if m.status == "waiting" && m.intent && !m.paused && !m.canceled && m.gate != "pending" {
			if m.cleanup {
				return true
			}
			m.status, m.intent = "queued", false
			m.generation++
		}
	case "resume", "retry":
		if m.status == "running" || m.cleanup || m.canceled {
			return true
		}
		if m.status == "succeeded" {
			return false
		}
		if m.gate == "pending" {
			m.status, m.paused = "waiting", false
			return false
		}
		if m.status != "queued" {
			m.generation++
			m.paused, m.intent = false, false
		}
		if !m.completed {
			m.reconciliations++
			if !m.proof {
				m.status = "needs_attention"
				return true
			}
			m.completed = true
		}
		if m.gate == "" {
			m.gate, m.status, m.history = "pending", "waiting", 1
			m.gateGeneration = m.generation
		} else {
			if m.gate == "accepted" {
				m.gate = "consumed"
				m.history++
			}
			m.status, m.after = "succeeded", true
		}
		m.recoverable = false
	default:
		panic("unknown sequence operation: " + op)
	}
	return false
}

type recoverySequenceCase struct {
	boundary string
	ops      []string
}

// Enumerate recovery-probe words of length zero through two at selected cuts of
// the scenario traces, stopping at the case budget. Fixed budgets cap both
// SQLite fixtures and trace depth;
// this is bounded interleaving exploration, not an exhaustive state-space claim.
func recoverySequenceCases() []recoverySequenceCase {
	seeds := []recoverySequenceCase{
		{"effect", strings.Fields("retry reopen retry bad-proof retry proof resume answer queue queue resume reopen resume")},
		{"checkpoint", strings.Fields("resume reopen resume answer queue queue resume reopen resume")},
		{"gate", strings.Fields("resume answer answer queue queue reopen resume recover resume")},
		{"accepted", strings.Fields("reopen recover queue queue reopen resume resume")},
		{"consumed", strings.Fields("reopen recover queue queue resume reopen resume")},
		{"gate", strings.Fields("pause answer queue reopen queue resume reopen resume")},
		{"gate", strings.Fields("answer cleanup queue resume recover clean queue queue resume")},
		{"gate", strings.Fields("owner-loss stale answer owner-loss stale queue queue resume stale")},
		{"gate", strings.Fields("answer cancel answer queue resume reopen recover retry stale")},
		{"gate", strings.Fields("answer request reopen request resume request reopen resume")},
	}
	const caseBudget, depthBudget = 64, 18
	words := [][]string{{}, {"recover"}, {"reopen"}, {"stale"}, {"recover", "recover"}, {"reopen", "reopen"}, {"reopen", "recover"}, {"recover", "reopen"}, {"stale", "reopen"}, {"reopen", "stale"}, {"stale", "stale"}, {"recover", "stale"}, {"stale", "recover"}}
	var out []recoverySequenceCase
	for round, word := range words {
		for _, seed := range seeds {
			cut := 0
			if round%2 == 0 {
				cut = len(seed.ops) / 2
			}
			if seed.boundary == "checkpoint" && cut == 0 && slices.Contains(word, "stale") {
				// Lost publication alone has not revoked the stopped owner's
				// durable lease. Probe it only after the first recovery.
				cut = 2
			}
			ops := append([]string{}, seed.ops[:cut]...)
			ops = append(ops, word...)
			ops = append(ops, seed.ops[cut:]...)
			if len(ops) > depthBudget {
				panic("recovery sequence exceeds depth budget")
			}
			out = append(out, recoverySequenceCase{seed.boundary, ops})
			if len(out) == caseBudget {
				return out
			}
		}
	}
	return out
}

// Receipts live outside SQLite and survive closing/reopening the journal. The
// mutex keeps this fixture valid under the race detector and accidental fanout.
type recoverySequenceReceipts struct {
	mu      sync.Mutex
	values  map[string]ActionResult[actionOutput]
	effects map[string]int
	proof   string
}

type recoverySequenceJournal struct {
	*SQLiteStore
	loseEffect, loseCheckpoint bool
	afterGate                  func(context.Context, ExternalInputGate) error
	afterConsume               func()
	stale                      *Run
}

func (j *recoverySequenceJournal) AdmitAction(ctx context.Context, a ActionAttempt) error {
	if err := j.SQLiteStore.AdmitAction(ctx, a); err != nil {
		return err
	}
	if j.stale == nil {
		f := ctx.Value(fenceKey{}).(executionFence)
		j.stale = &Run{ID: f.id, Generation: f.generation, Owner: f.owner}
	}
	return nil
}

func (j *recoverySequenceJournal) CheckpointAction(ctx context.Context, a ActionAttempt) error {
	if j.loseEffect {
		return errors.New("fixture lost action completion publication")
	}
	return j.SQLiteStore.CheckpointAction(ctx, a)
}

func (j *recoverySequenceJournal) Save(ctx context.Context, r *Run) error {
	if j.loseCheckpoint {
		return errors.New("fixture lost run checkpoint publication")
	}
	return j.SQLiteStore.Save(ctx, r)
}

func (j *recoverySequenceJournal) EnsureInputGate(ctx context.Context, g ExternalInputGate) (ExternalInputGate, error) {
	g, err := j.SQLiteStore.EnsureInputGate(ctx, g)
	if err == nil && j.afterGate != nil {
		err = j.afterGate(ctx, g)
	}
	return g, err
}

func (j *recoverySequenceJournal) ConsumeInput(ctx context.Context, id string) (ExternalInputGate, error) {
	g, err := j.SQLiteStore.ConsumeInput(ctx, id)
	if err == nil && j.afterConsume != nil {
		j.afterConsume()
	}
	return g, err
}

type recoverySequenceHarness struct {
	t        *testing.T
	ctx      context.Context
	e        *Executor
	j        *recoverySequenceJournal
	receipts *recoverySequenceReceipts
	id       string
	gate     *ExternalInputGate
	first    *ActionAttempt
	snapshot []byte
	request  int64
}

func newRecoverySequenceHarness(t *testing.T, boundary string) *recoverySequenceHarness {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(stop)
	e, s := durableExecutor(t, recoverySequenceSource, nil)
	h := &recoverySequenceHarness{t: t, ctx: ctx, e: e, j: &recoverySequenceJournal{SQLiteStore: s}, receipts: &recoverySequenceReceipts{values: map[string]ActionResult[actionOutput]{}, effects: map[string]int{}}}
	t.Cleanup(func() { _ = h.j.SQLiteStore.Close() })
	e.Store = h.j
	var unused atomic.Int32
	spec := readSpec(&unused)
	spec.Effect = ActionExternalMutation
	spec.Handler = func(_ context.Context, ac ActionContext, input actionInput) (ActionResult[actionOutput], error) {
		h.receipts.mu.Lock()
		defer h.receipts.mu.Unlock()
		h.receipts.effects[input.Value]++
		result := ActionResult[actionOutput]{Output: actionOutput{input.Value}, Evidence: json.RawMessage(`{"digest":"fixture"}`), Receipt: json.RawMessage(`{"sequence":"external-receipt"}`)}
		h.receipts.values[ac.OperationKey] = result
		return result, nil
	}
	spec.Reconcile = func(_ context.Context, ac ActionContext, cp ActionCheckpoint[actionInput, actionOutput]) (ActionReconciliation[actionOutput], error) {
		h.receipts.mu.Lock()
		defer h.receipts.mu.Unlock()
		result, found := h.receipts.values[ac.OperationKey]
		if !found || result.Output.Value != cp.Input.Value {
			return ActionReconciliation[actionOutput]{}, errors.New("external operation receipt missing")
		}
		if h.receipts.proof == "" {
			return ActionReconciliation[actionOutput]{Outcome: "unknown"}, nil
		}
		proof := json.RawMessage(`{"external_receipt":"verified"}`)
		if h.receipts.proof == "invalid" {
			proof = nil
		}
		return ActionReconciliation[actionOutput]{Outcome: "completed", Result: result, Proof: proof}, nil
	}
	registerTestAction(t, e, spec)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	h.j.loseEffect = boundary == "effect"
	h.j.loseCheckpoint = boundary == "checkpoint"
	if boundary == "accepted" {
		h.j.afterGate = func(ctx context.Context, g ExternalInputGate) error {
			_, err := s.AcceptInput(ctx, g.OriginID, g.ID, sequenceAnswer(g))
			cancel()
			return err
		}
	}
	run, err := e.Run(runCtx, RunRequest{Ref: "workflows/main.yml"})
	if run == nil {
		t.Fatal("initial admission failed", err)
	}
	h.id = run.ID
	if boundary == "consumed" {
		gates, loadErr := s.Inputs(ctx, h.id)
		if loadErr != nil || len(gates) != 1 {
			t.Fatal("initial gate", gates, loadErr)
		}
		if _, err = s.AcceptInput(ctx, h.id, gates[0].ID, sequenceAnswer(gates[0])); err != nil {
			t.Fatal(err)
		}
		h.j.afterConsume = cancel
		run, err = e.Resume(runCtx, h.id, nil, false)
	}
	if boundary == "gate" && err != nil {
		t.Fatal("ordinary initial execution", err)
	}
	if boundary != "gate" && err == nil {
		t.Fatal("fault boundary was not stimulated", boundary, run)
	}
	h.j.loseEffect, h.j.loseCheckpoint = false, false
	h.j.afterGate, h.j.afterConsume = nil, nil
	return h
}

func sequenceAnswer(g ExternalInputGate) ExternalInputAnswer {
	return ExternalInputAnswer{AnswerID: "sequence-answer", EvidenceID: g.EvidenceID, Value: json.RawMessage(`"approved"`)}
}

func (h *recoverySequenceHarness) operation(op string) error {
	t, ctx, s := h.t, h.ctx, h.j.SQLiteStore
	switch op {
	case "recover":
		return s.Recover(ctx)
	case "reopen":
		dir := s.Dir
		if err := s.Close(); err != nil {
			return err
		}
		reopened, err := OpenSQLite(dir)
		if err != nil {
			return err
		}
		h.j.SQLiteStore = reopened
		return h.j.Recover(ctx)
	case "resume", "retry":
		_, err := h.e.Resume(ctx, h.id, nil, op == "retry")
		return err
	case "queue":
		return s.QueueInputContinuations(ctx, 8)
	case "request":
		run, err := s.QueueResume(ctx, h.id, "sequence-request", false, 8)
		if err == nil {
			if h.request != 0 && run.Generation != h.request {
				t.Fatal("duplicate request identity changed execution", run.Generation, h.request)
			}
			h.request = run.Generation
		}
		return err
	case "answer":
		_, err := s.AcceptInput(ctx, h.id, h.gate.ID, sequenceAnswer(*h.gate))
		if err != nil && !errors.Is(err, ErrExternalInput) {
			t.Fatal("answer lost conflict identity", err)
		}
		return err
	case "proof", "bad-proof":
		h.receipts.mu.Lock()
		h.receipts.proof = "valid"
		if op == "bad-proof" {
			h.receipts.proof = "invalid"
		}
		h.receipts.mu.Unlock()
	case "pause", "owner-loss":
		run, _, err := s.Load(ctx, h.id)
		if err != nil {
			return err
		}
		if op == "pause" {
			return s.InterruptInput(ctx, h.id, run.Generation)
		}
		previous := run.Status
		run.Status = RunStatusRunning
		if err := s.Claim(ctx, run, previous); err != nil {
			return err
		}
		h.j.stale = run
		return s.Recover(ctx)
	case "cancel":
		return s.RequestCancel(ctx, h.id)
	case "cleanup":
		run, _, err := s.Load(ctx, h.id)
		if err != nil {
			return err
		}
		record := runtimeexec.Record{ID: "sequence-cleanup", RunID: h.id, Generation: run.Generation, State: "uncertain"}
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		// This is an unresolved fake invocation, never a process/runtime launch.
		_, err = s.db.ExecContext(ctx, "INSERT INTO invocations VALUES(?,?,?,?,?,0)", record.ID, h.id, run.Generation, record.State, data)
		return err
	case "clean":
		return s.UpdateInvocation(ctx, runtimeexec.Record{ID: "sequence-cleanup", RunID: h.id, Generation: 1, State: "cleaned"})
	case "stale":
		if h.j.stale == nil || h.first == nil {
			t.Fatal("stale-owner probe lacks an actual admitted owner")
		}
		stale := *h.j.stale
		stale.Status = RunStatusSucceeded
		fenced := fenceContext(ctx, &stale)
		if err := s.Save(fenced, &stale); err == nil {
			t.Fatal("stale owner published completion")
		}
		if _, _, err := s.Begin(fenced, h.id, "forbidden", "effect", 1, true); err == nil {
			t.Fatal("stale owner admitted a step")
		}
		if err := s.Complete(fenced, h.first.Attempt, StepExecution{Status: RunStatusFailed}); err == nil {
			t.Fatal("stale owner changed a completed attempt")
		}
		candidate := *h.first
		candidate.Revision++
		if err := s.CheckpointAction(fenced, candidate); err == nil {
			t.Fatal("stale owner published action completion")
		}
		candidate = *h.first
		candidate.Attempt.ID, candidate.Context.AttemptID = "forbidden", "forbidden"
		candidate.Attempt.Number++
		candidate.Context.Attempt = candidate.Attempt.Number
		candidate.Context.Generation = stale.Generation
		candidate.Attempt.Status = RunStatusRunning
		candidate.Attempt.FinishedAt = time.Time{}
		candidate.Attempt.Result = StepExecution{}
		candidate.State, candidate.Revision = "admitted", 1
		candidate.Result, candidate.Error, candidate.Reconciliations = ActionValue{}, "", nil
		h.checkUnfencedActionAdmission(candidate)
		if err := s.AdmitAction(fenced, candidate); err == nil {
			t.Fatal("stale owner admitted a registered mutation")
		}
	default:
		t.Fatal("unknown operation", op)
	}
	return nil
}

// Use the compatibility context on a disposable copy of the same journal to
// remove only ownership fencing. An uncanceled fresh attempt must be admissible
// there: uniqueness or another unrelated denial cannot satisfy the stale probe.
// Canceled traces instead verify the independent cancellation admission guard.
func (h *recoverySequenceHarness) checkUnfencedActionAdmission(candidate ActionAttempt) {
	h.t.Helper()
	ctx, s := h.ctx, h.j.SQLiteStore
	dir := h.t.TempDir()
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", filepath.Join(dir, "state.db")); err != nil {
		h.t.Fatal("copy journal for unfenced admission control", err)
	}
	copy, err := OpenSQLite(dir)
	if err != nil {
		h.t.Fatal(err)
	}
	defer copy.Close()
	control, err := copy.InputControl(ctx, h.id)
	if err != nil {
		h.t.Fatal(err)
	}
	canceled, err := copy.CancellationRequested(ctx, h.id)
	if err != nil {
		h.t.Fatal(err)
	}
	// ctx is the harness context, without an executionFence. This exercises the
	// same transaction and constraints as the stale call, except checkFence.
	err = copy.AdmitAction(ctx, candidate)
	if control.Canceled || canceled {
		if !errors.Is(err, ErrExternalInputCanceled) {
			h.t.Fatal("unfenced canceled admission lost its control denial", err)
		}
	} else if err != nil {
		h.t.Fatal("stale admission candidate has an unrelated rejection", err)
	}
}

func (h *recoverySequenceHarness) check(m recoverySequenceModel) {
	h.t.Helper()
	t, ctx, s := h.t, h.ctx, h.j.SQLiteStore
	run, snapshot, err := s.Load(ctx, h.id)
	if err != nil || run.ID != h.id || run.OriginID != h.id || run.Generation != m.generation || run.Status != m.status {
		t.Fatalf("run/model mismatch: run=%+v model=%+v err=%v", run, m, err)
	}
	if snapshot.Definitions["workflows/main.yml"] == nil {
		t.Fatal("admitted definition identity lost")
	}
	snapshotBytes, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if h.snapshot == nil {
		h.snapshot = snapshotBytes
	} else if !slices.Equal(h.snapshot, snapshotBytes) {
		t.Fatal("admitted snapshot changed across recovery")
	}
	control, err := s.InputControl(ctx, h.id)
	if err != nil || control.Paused != m.paused || control.Canceled != m.canceled || control.Continuation != m.intent {
		t.Fatalf("control/model mismatch: %+v model=%+v err=%v", control, m, err)
	}
	canceled, err := s.CancellationRequested(ctx, h.id)
	if err != nil || canceled != m.canceled {
		t.Fatal("durable cancellation/model mismatch", canceled, m.canceled, err)
	}
	gates, err := s.Inputs(ctx, h.id)
	wantGates := 0
	if m.gate != "" {
		wantGates = 1
	}
	if err != nil || len(gates) != wantGates {
		t.Fatalf("gate count: %+v model=%+v err=%v", gates, m, err)
	}
	if len(gates) != 0 {
		g := gates[0]
		if h.gate == nil {
			copy := g
			h.gate = &copy
		}
		original := h.gate
		if g.ID != original.ID || g.Generation != m.gateGeneration || g.Fingerprint != original.Fingerprint || g.OriginID != h.id || g.RunID != h.id || g.JobID != "review" || g.StepID != "question" || g.State != m.gate || len(g.History) != m.history || (g.Answer != nil) != m.answered {
			t.Fatalf("gate identity/history/model mismatch: %+v original=%+v model=%+v", g, original, m)
		}
		if m.answered && (g.Answer.AnswerID != "sequence-answer" || string(g.Answer.Value) != `"approved"`) {
			t.Fatal("accepted answer lost or replaced", g)
		}
		wantHistory := []string{"pending"}
		if m.answered {
			wantHistory = append(wantHistory, "accepted")
		}
		if m.gate == "consumed" || m.gate == "canceled" {
			wantHistory = append(wantHistory, m.gate)
		}
		for i, state := range wantHistory {
			if g.History[i].State != state || g.History[i].Generation > m.generation {
				t.Fatal("gate transition history changed", g.History, wantHistory)
			}
		}
	}
	actions, err := s.ActionAttempts(ctx, h.id)
	wantActions := 1
	if m.after {
		wantActions++
	}
	if err != nil || len(actions) != wantActions {
		t.Fatalf("action history count: %+v model=%+v err=%v", actions, m, err)
	}
	a := actions[0]
	if a.Context.RunID != h.id || a.Context.JobID != "mutation" || a.Context.StepID != "write" || a.Context.Iteration != 1 || a.Context.Generation != 1 || a.Context.OperationKey == "" {
		t.Fatal("mutation admission identity/model mismatch", a.Context)
	}
	if h.first == nil {
		copy := a
		h.first = &copy
	}
	wantState := "admitted"
	if m.completed {
		wantState = "completed"
	}
	if a.Context != h.first.Context || a.Attempt.ID != h.first.Attempt.ID || a.Attempt.Number != 1 || a.State != wantState || len(a.Reconciliations) != m.reconciliations || a.InputFingerprint != h.first.InputFingerprint || a.BindingsFingerprint != h.first.BindingsFingerprint {
		t.Fatalf("action identity/history/model mismatch: %+v original=%+v model=%+v", a, h.first, m)
	}
	if m.completed && len(a.Result.Receipt) == 0 {
		t.Fatal("completed mutation lost its external receipt", a)
	}
	for i, observation := range a.Reconciliations {
		wantOutcome := "unknown"
		if m.completed && i == len(a.Reconciliations)-1 {
			wantOutcome = "completed"
		}
		if observation.Outcome != wantOutcome || observation.Generation <= a.Context.Generation || observation.Generation > m.generation || wantOutcome == "completed" && len(observation.Proof) == 0 {
			t.Fatal("mutation reconciliation history/model mismatch", a.Reconciliations, m)
		}
	}
	attempts, err := s.Attempts(ctx, h.id)
	if err != nil || len(attempts) != wantActions {
		t.Fatal("unexpected or missing physical attempts", attempts, err)
	}
	for i, attempt := range attempts {
		if attempt.ID != actions[i].Attempt.ID || attempt.Number != 1 || attempt.RunID != h.id || (i > 0 || m.completed) && attempt.Status != RunStatusSucceeded {
			t.Fatal("physical attempt identity/status changed", attempt, actions[i])
		}
	}
	rows, err := s.db.QueryContext(ctx, "SELECT generation FROM executions WHERE run_id=? ORDER BY generation", h.id)
	if err != nil {
		t.Fatal(err)
	}
	var executions int64
	for rows.Next() {
		executions++
		var generation int64
		if err := rows.Scan(&generation); err != nil || generation != executions {
			_ = rows.Close()
			t.Fatal("lost or duplicate execution identity", generation, executions, err)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || executions != m.generation {
		t.Fatal("lost or duplicate execution admission", executions, m.generation, err)
	}
	if (s.CheckInvocationCleanup(ctx, h.id) != nil) != m.cleanup {
		t.Fatal("cleanup barrier/model mismatch", m)
	}
	h.receipts.mu.Lock()
	defer h.receipts.mu.Unlock()
	wantAfter := 0
	if m.after {
		wantAfter = 1
	}
	if h.receipts.effects["mutation"] != 1 || h.receipts.effects["after"] != wantAfter || len(h.receipts.effects) != wantActions || len(h.receipts.values) != wantActions {
		t.Fatalf("external effect/model mismatch: %+v model=%+v", h.receipts.effects, m)
	}
}

func TestModelBasedRecoverySequences(t *testing.T) {
	cases := recoverySequenceCases()
	if len(cases) != 64 || !reflect.DeepEqual(cases, recoverySequenceCases()) {
		t.Fatal("sequence budget or deterministic enumeration changed")
	}
	for i, test := range cases {
		t.Run(fmt.Sprintf("%02d-%s", i, test.boundary), func(t *testing.T) {
			trace := []string{"start:" + test.boundary}
			defer func() {
				if t.Failed() {
					t.Logf("replay: go test ./pkg/workflows -run '^TestModelBasedRecoverySequences/%02d-%s$' -count=1\noperations: %s", i, test.boundary, strings.Join(trace, " -> "))
				}
			}()
			h := newRecoverySequenceHarness(t, test.boundary)
			model := recoverySequenceInitial(test.boundary)
			h.check(model)
			for _, op := range test.ops {
				trace = append(trace, op)
				denied := model.apply(op)
				err := h.operation(op)
				if (err != nil) != denied {
					t.Fatalf("operation %s denial/model mismatch: err=%v denied=%v model=%+v", op, err, denied, model)
				}
				if denied && !model.completed && (op == "retry" || op == "resume") && !errors.Is(err, ErrActionIntegrity) {
					t.Fatal("uncertain mutation lost its integrity denial", err)
				}
				h.check(model)
			}
		})
	}
}
