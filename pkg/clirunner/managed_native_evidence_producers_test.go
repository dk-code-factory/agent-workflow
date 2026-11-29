package clirunner

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Validate only retained producer joins, not the external 35-case acceptance
// policy. Absent optional producers in older unit projections are not invented.
func validateNativeProducerEvidence(rows []nativeEvidenceRow) error {
	records := map[string]*nativeEvidenceDocument{}
	counts := map[string]map[string]int{}
	markers := map[string]bool{}
	for _, row := range rows {
		if row.Document != nil {
			records[row.Phase+"/"+row.Kind+"/"+row.SourceID] = row.Document
			if counts[row.Phase] == nil {
				counts[row.Phase] = map[string]int{}
			}
			counts[row.Phase][row.Kind]++
		}
	}
	for _, row := range rows {
		if row.Kind == "store-checkpoint" {
			if row.Phase == "" || markers[row.Phase] || len(row.Tables) != 8 {
				return errors.New("missing or repeated complete store checkpoint")
			}
			markers[row.Phase] = true
			expected := strings.Fields("usage-invocation usage-observation message attempt worker runtime receipt session-counter")
			for i, table := range row.Tables {
				if table.Kind != expected[i] || table.Rows < 0 || table.Rows != counts[row.Phase][table.Kind] {
					return errors.New("store checkpoint query/count mismatch")
				}
			}
		}
		d := row.Document
		if d == nil {
			continue
		}
		var originals []*nativeEvidenceOriginalAdmission
		if d.Admission != nil {
			originals = append(originals, d.Admission.Original)
		}
		if d.Recovery != nil {
			originals = append(originals, d.Recovery.Original)
		}
		if d.SDK != nil {
			originals = append(originals, d.SDK.Original)
		}
		for _, a := range originals {
			if a == nil {
				continue
			}
			if a.Message != row.SourceID || a.Started.IsZero() || len(a.Boundary) != 64 || a.Ceiling == nil || *a.Ceiling < 0 {
				return errors.New("original admission identity/boundary/ceiling missing")
			}
			if task := a.Task; task != nil {
				turn := records[row.Phase+"/attempt/"+a.Message]
				parent := records[row.Phase+"/attempt/"+task.Parent]
				if a.Worker != "" || task.Attempt.ID != a.Message || task.Parent == "" || len(task.ConversationSHA) != 64 || len(task.PersistedSHA) != 64 || task.Deadline.IsZero() || turn == nil || parent == nil || parent.Conversation == nil || task.Attempt.Run != turn.Run || parent.Run != turn.Run || !task.Attempt.Started.Equal(a.Started) || !turn.Started.Equal(a.Started) || !parent.Conversation.Deadline.Equal(task.Deadline) {
					return errors.New("original conversation admission lacks actual parent/turn/deadline join")
				}
			} else {
				message := records[row.Phase+"/message/"+a.Message]
				worker := records[row.Phase+"/worker/"+a.Worker]
				if a.Worker == "" || message == nil || worker == nil || message.Worker != a.Worker || !message.Started.Equal(a.Started) || worker.Remaining != nil && *worker.Remaining > *a.Ceiling {
					return errors.New("original worker admission lacks actual message/worker join")
				}
			}
		}
		if counter := d.Counter; counter != nil {
			// SDK cost records carry identity/total fields absent from generic/skill
			// UsageObservation highwaters. Classification precedes the origin join.
			sdkFields := counter.Profile != "" || counter.Session != "" || counter.Model != "" || counter.Invocation != "" || counter.Receipt != "" || counter.TotalUSD != nil
			sdk := sdkFields
			genericSession := false
			for key, actual := range records {
				if !strings.HasPrefix(key, row.Phase+"/usage-invocation/") || actual.Provider != "claude-sdk" || actual.SessionID == "" {
					continue
				}
				// Generic/skill highwaters use worker/session keys and session scope;
				// SDK cost baselines retain a session/profile key even if Profile is lost.
				generic := "claude-sdk\x00" + actual.Worker + "\x00" + actual.SessionID
				if !sdkFields && actual.RunID == row.SourceID && counter.Scope == "session" && (row.Key == generic || counter.CounterBasis != "" && row.Key == generic+"\x00"+counter.CounterBasis) {
					genericSession = true
					continue
				}
				if strings.HasPrefix(row.Key, "claude-sdk\x00"+actual.SessionID+"\x00") {
					sdk = true
				}
			}
			// A valid generic/skill match governs this counter across all invocations.
			if !sdk || genericSession {
				continue
			}
			if row.SourceID == "" || counter.Profile == "" || counter.Session == "" || counter.Model == "" || counter.Invocation == "" || counter.Receipt == "" || counter.TotalUSD == nil || *counter.TotalUSD < 0 || row.Key != "claude-sdk\x00"+counter.Session+"\x00"+counter.Profile {
				return errors.New("SDK session baseline identity/value mismatch")
			}
			invocation := records[row.Phase+"/usage-invocation/"+counter.Invocation]
			if invocation == nil || invocation.RunID != row.SourceID || invocation.SessionID != counter.Session || invocation.Model != counter.Model || invocation.Provider != "claude-sdk" {
				return errors.New("SDK session baseline lacks actual usage identity")
			}
		}
	}
	return nil
}

func TestManagedNativeEvidenceOriginalAdmissionProducers(t *testing.T) {
	started := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	original := map[string]any{"worker_id": "worker", "message_id": "message", "started_at": started, "boundary_sha256": strings.Repeat("b", 64), "remaining_ceiling": 2, "prompt": "SECRET_PROMPT"}
	project := func() *nativeEvidenceDocument {
		raw, err := json.Marshal(map[string]any{"managed_codex_admission": map[string]any{"invocation_id": "message", "original_generation": 1, "state": "active", "admission": original}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := projectNativeDocument(raw, "usage-observation")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	makeRows := func() []nativeEvidenceRow {
		return []nativeEvidenceRow{
			{Kind: "message", Phase: "joined", SourceID: "message", Document: &nativeEvidenceDocument{Worker: "worker", Started: started}},
			{Kind: "worker", Phase: "joined", SourceID: "worker", Document: &nativeEvidenceDocument{}},
			{Kind: "usage-observation", Phase: "joined", SourceID: "message", Document: project()},
		}
	}
	rows := makeRows()
	if err := validateNativeEvidence(rows); err != nil {
		t.Fatal(err)
	}
	for _, remaining := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("remaining-%d", remaining), func(t *testing.T) {
			valid := makeRows()
			valid[1].Document.Remaining = &remaining
			if err := validateNativeEvidence(valid); err != nil {
				t.Fatal(err)
			}
		})
	}
	raw, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(raw), "SECRET_") {
		t.Fatal("original admission leaked payload", err)
	}
	for _, mode := range []string{"foreign-message", "foreign-worker", "missing-boundary", "missing-ceiling", "foreign-start", "excess-remaining"} {
		t.Run(mode, func(t *testing.T) {
			bad := makeRows()
			a := bad[2].Document.Admission.Original
			switch mode {
			case "foreign-message":
				a.Message = "foreign"
			case "foreign-worker":
				a.Worker = "foreign"
			case "missing-boundary":
				a.Boundary = ""
			case "missing-ceiling":
				a.Ceiling = nil
			case "foreign-start":
				a.Started = a.Started.Add(time.Second)
			case "excess-remaining":
				remaining := 3
				bad[1].Document.Remaining = &remaining
			}
			if validateNativeEvidence(bad) == nil {
				t.Fatal("broken original admission accepted")
			}
		})
	}
	// A conversation admission is a distinct actual turn joined to its parent;
	// parent budget/deadline survive while its mutable Calls can advance.
	task := map[string]any{"attempt": map[string]any{"id": "message", "run_id": "run", "started_at": started, "result": "SECRET_RESULT"}, "parent_id": "parent", "conversation_sha256": strings.Repeat("c", 64), "persisted_conversation_sha256": strings.Repeat("d", 64), "deadline": started.Add(time.Hour)}
	delete(original, "worker_id")
	original["task"] = task
	conversationRows := func() []nativeEvidenceRow {
		return []nativeEvidenceRow{
			{Kind: "attempt", Phase: "joined", SourceID: "message", Document: &nativeEvidenceDocument{Run: "run", Started: started}},
			{Kind: "attempt", Phase: "joined", SourceID: "parent", Document: &nativeEvidenceDocument{Run: "run", Conversation: &nativeEvidenceConversation{Calls: 1, MaxCalls: 3, Deadline: started.Add(time.Hour)}}},
			{Kind: "usage-observation", Phase: "joined", SourceID: "message", Document: project()},
		}
	}
	if err = validateNativeEvidence(conversationRows()); err != nil {
		t.Fatal(err)
	}
	t.Run("parent-calls-advanced", func(t *testing.T) {
		valid := conversationRows()
		valid[1].Document.Conversation.Calls++
		if err := validateNativeEvidence(valid); err != nil {
			t.Fatal(err)
		}
	})
	for _, mode := range []string{"foreign-parent", "foreign-parent-run", "missing-parent-run", "changed-deadline", "missing-conversation-hash"} {
		t.Run(mode, func(t *testing.T) {
			bad := conversationRows()
			a := bad[2].Document.Admission.Original.Task
			switch mode {
			case "foreign-parent":
				a.Parent = "foreign"
			case "foreign-parent-run":
				bad[1].Document.Run = "foreign-run"
			case "missing-parent-run":
				bad[1].Document.Run = ""
			case "changed-deadline":
				a.Deadline = a.Deadline.Add(time.Second)
			case "missing-conversation-hash":
				a.PersistedSHA = ""
			}
			if validateNativeEvidence(bad) == nil {
				t.Fatal("broken original conversation join accepted")
			}
		})
	}
	raw, err = json.Marshal(conversationRows())
	if err != nil || strings.Contains(string(raw), "SECRET_") {
		t.Fatal("nested attempt leaked", err)
	}
}

func TestManagedNativeEvidenceSessionCounterAndUnknownPhases(t *testing.T) {
	root := t.TempDir()
	store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	run := &workflows.Run{ID: "producer-phases", Status: workflows.RunStatusQueued, Version: 1, Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{}); err != nil {
		t.Fatal(err)
	}
	identity := workflows.UsageIdentity{ID: "actual-invocation", RunID: run.ID, Kind: "worker", WorkerID: "worker", Provider: "claude-sdk", Model: "fixture", SessionID: "actual-session"}
	if err = store.BeginUsage(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	collector := newManagedNativeEvidence(t, root)
	defer managedNativeCollectors.Delete(root)
	collector.observe("unknown-before", store, run.ID)
	// Resume uncertainty is represented by a second read of unchanged real SQL,
	// never a synthesized completed/zero charge or a fabricated SDK UUID.
	collector.observe("unknown-after", store, run.ID)
	unknownSummary := func(summary workflows.UsageSummary) bool {
		return summary.InputTokens == nil && summary.OutputTokens == nil && !summary.Complete && summary.CostUSD == nil && !summary.CostComplete
	}
	summaries := 0
	for _, row := range collector.rows {
		if row.Summary != nil {
			summaries++
			if !unknownSummary(*row.Summary) {
				t.Fatal("unknown summary inflated", row.Phase, row.Summary)
			}
		}
	}
	if summaries != 2 {
		t.Fatal("repeated unknown summaries missing", summaries)
	}
	for _, mode := range []string{"known-zero-subtotal", "fabricated-zero-total", "fabricated-cost-complete", "fabricated-complete-zero-total"} {
		t.Run(mode, func(t *testing.T) {
			zero := 0.0
			for _, row := range collector.rows {
				if row.Summary == nil {
					continue
				}
				candidate := *row.Summary
				switch mode {
				case "known-zero-subtotal":
					candidate.KnownCostUSD = &zero
				case "fabricated-zero-total":
					candidate.CostUSD = &zero
				case "fabricated-cost-complete":
					candidate.CostComplete = true
				case "fabricated-complete-zero-total":
					candidate.CostUSD, candidate.CostComplete = &zero, true
				}
				if unknownSummary(candidate) != (mode == "known-zero-subtotal") {
					t.Fatal("unknown total/subtotal distinction lost", row.Phase, candidate)
				}
			}
		})
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "state", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	total := 0.125
	counter := nativeEvidenceSessionCounter{Profile: "fixture-profile", Model: identity.Model, Session: identity.SessionID, Invocation: identity.ID, Receipt: strings.Repeat("e", 64), TotalUSD: &total}
	raw, err := json.Marshal(counter)
	if err != nil {
		t.Fatal(err)
	}
	key := "claude-sdk\x00" + identity.SessionID + "\x00" + counter.Profile
	if _, err = db.Exec(`INSERT INTO usage_session_counters(origin_id,scope_key,record) VALUES(?,?,?)`, run.ID, key, raw); err != nil {
		t.Fatal(err)
	}
	collector.observe("settled-after", store, run.ID)
	if collector.err != nil {
		t.Fatal(collector.err)
	}
	if err = validateNativeEvidence(collector.rows); err != nil {
		t.Fatal(err)
	}
	counterCount, markers := 0, 0
	for _, row := range collector.rows {
		if row.Kind == "session-counter" {
			counterCount++
			if row.Phase != "settled-after" || row.Document.Counter.TotalUSD == nil || *row.Document.Counter.TotalUSD != total {
				t.Fatal("actual baseline lost")
			}
		}
		if row.Kind == "store-checkpoint" {
			markers++
			if row.Tables[7].Rows != map[string]int{"unknown-before": 0, "unknown-after": 0, "settled-after": 1}[row.Phase] {
				t.Fatal("queried absence/count missing")
			}
		}
	}
	if counterCount != 1 || markers != 3 {
		t.Fatal("baseline observation/absence missing", counterCount, markers)
	}
	for _, basis := range []string{"", workflows.ClaudeChildUsageBasis} {
		name := "profileless-generic-counter"
		if basis != "" {
			name = "profileless-skill-counter"
		}
		t.Run(name, func(t *testing.T) {
			observation := workflows.UsageObservation{Scope: "session", CounterBasis: basis}
			encoded, err := json.Marshal(observation)
			if err != nil {
				t.Fatal(err)
			}
			document, err := projectNativeDocument(encoded, "session-counter")
			if err != nil {
				t.Fatal(err)
			}
			genericKey := identity.Provider + "\x00" + identity.WorkerID + "\x00" + identity.SessionID
			if basis != "" {
				genericKey += "\x00" + basis
			}
			valid := []nativeEvidenceRow{{Kind: "session-counter", Phase: "settled-after", SourceID: run.ID, Key: genericKey, Document: document}}
			for _, row := range collector.rows {
				if row.Kind == "usage-invocation" && row.Phase == "settled-after" {
					valid = append(valid, row)
				}
			}
			if len(valid) != 2 {
				t.Fatal("actual usage join missing", len(valid))
			}
			if err := validateNativeEvidence(valid); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, mode := range []string{"foreign-counter-session", "foreign-counter-invocation", "missing-counter-total", "missing-counter-profile", "foreign-counter-origin", "empty-counter-origin", "missing-profile-foreign-origin", "missing-profile-empty-origin", "wrong-checkpoint-count", "missing-table", "duplicate-phase", "reordered-table"} {
		t.Run(mode, func(t *testing.T) {
			encoded, _ := json.Marshal(collector.rows)
			var bad []nativeEvidenceRow
			if err := json.Unmarshal(encoded, &bad); err != nil {
				t.Fatal(err)
			}
			for i := range bad {
				row := &bad[i]
				if row.Document != nil && row.Document.Counter != nil {
					switch mode {
					case "foreign-counter-session":
						row.Document.Counter.Session = "foreign"
					case "foreign-counter-invocation":
						row.Document.Counter.Invocation = "foreign"
					case "missing-counter-total":
						row.Document.Counter.TotalUSD = nil
					case "missing-counter-profile":
						row.Document.Counter.Profile = ""
					case "foreign-counter-origin":
						row.SourceID = "foreign"
					case "empty-counter-origin":
						row.SourceID = ""
					case "missing-profile-foreign-origin":
						row.Document.Counter.Profile, row.SourceID = "", "foreign"
					case "missing-profile-empty-origin":
						row.Document.Counter.Profile, row.SourceID = "", ""
					}
				}
				if row.Kind == "store-checkpoint" && row.Phase == "settled-after" {
					switch mode {
					case "wrong-checkpoint-count":
						row.Tables[7].Rows = 0
					case "missing-table":
						row.Tables = row.Tables[:7]
					case "duplicate-phase":
						bad = append(bad, *row)
					case "reordered-table":
						row.Tables[0], row.Tables[1] = row.Tables[1], row.Tables[0]
					}
				}
			}
			if validateNativeEvidence(bad) == nil {
				t.Fatal("broken baseline/phase evidence accepted")
			}
		})
	}
	collision := identity
	collision.ID, collision.WorkerID, collision.SessionID = "collision-invocation", "other-worker", identity.WorkerID
	if err := store.BeginUsage(t.Context(), collision); err != nil {
		t.Fatal(err)
	}
	collector.observe("colliding-actual-invocations", store, run.ID)
	if collector.err != nil {
		t.Fatal(collector.err)
	}
	for _, basis := range []string{"", workflows.ClaudeChildUsageBasis} {
		name := "profileless-generic-multiple-invocations"
		if basis != "" {
			name = "profileless-skill-multiple-invocations"
		}
		t.Run(name, func(t *testing.T) {
			encoded, err := json.Marshal(workflows.UsageObservation{Scope: "session", CounterBasis: basis})
			if err != nil {
				t.Fatal(err)
			}
			document, err := projectNativeDocument(encoded, "session-counter")
			if err != nil {
				t.Fatal(err)
			}
			key := identity.Provider + "\x00" + identity.WorkerID + "\x00" + identity.SessionID
			if basis != "" {
				key += "\x00" + basis
			}
			valid := []nativeEvidenceRow{{Kind: "session-counter", Phase: "colliding-actual-invocations", SourceID: run.ID, Key: key, Document: document}}
			actual := map[string]*nativeEvidenceDocument{}
			for _, row := range collector.rows {
				if row.Kind == "usage-invocation" && row.Phase == "colliding-actual-invocations" {
					valid = append(valid, row)
					actual[row.SourceID] = row.Document
				}
			}
			a, b := actual[identity.ID], actual[collision.ID]
			if len(valid) != 3 || a == nil || b == nil || a.Worker != identity.WorkerID || a.SessionID != identity.SessionID || b.SessionID != a.Worker || b.Worker != collision.WorkerID || a.RunID != run.ID || b.RunID != run.ID || a.Provider != "claude-sdk" || b.Provider != a.Provider {
				t.Fatal("actual same-phase/origin worker-session collision missing", actual)
			}
			if err := validateNativeEvidence(valid); err != nil {
				t.Fatal("valid highwater rejected by unrelated invocation", err)
			}
		})
	}
	for _, basis := range []string{"", workflows.ClaudeChildUsageBasis} {
		name := "actual-generic-counter"
		if basis != "" {
			name = "actual-skill-counter"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			run := &workflows.Run{ID: "actual-producer", Status: workflows.RunStatusQueued, Version: 1, Jobs: map[string]workflows.JobExecution{}}
			if err := store.Admit(t.Context(), run, workflows.Snapshot{}); err != nil {
				t.Fatal(err)
			}
			id := workflows.UsageIdentity{ID: "actual-A", RunID: run.ID, Kind: "worker", WorkerID: "worker-A", Provider: "claude-sdk", Model: "claude-sonnet-4-6", SessionID: "session-A"}
			other := id
			other.ID, other.WorkerID, other.SessionID = "actual-B", "worker-B", id.WorkerID
			for _, actual := range []workflows.UsageIdentity{id, other} {
				if err := store.BeginUsage(t.Context(), actual); err != nil {
					t.Fatal(err)
				}
			}
			update := workflows.UsageUpdate{CounterBasis: basis, Provider: id.Provider, Model: id.Model, SessionID: id.SessionID, Final: true, Usage: map[string]any{"total": map[string]any{"input_tokens": 16, "output_tokens": 3, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}, CostUSD: 0.125}
			if err := store.ObserveUsage(t.Context(), id, update); err != nil {
				t.Fatal(err)
			}
			capture := newManagedNativeEvidence(t, root)
			defer managedNativeCollectors.Delete(root)
			capture.observe("actual-producer", store, run.ID)
			if capture.err != nil {
				t.Fatal(capture.err)
			}
			counters, invocations := 0, 0
			for _, row := range capture.rows {
				if row.Kind == "usage-invocation" {
					invocations++
				}
				if row.Kind != "session-counter" {
					continue
				}
				counters++
				key := "claude-sdk\x00worker-A\x00session-A"
				if basis != "" {
					key += "\x00" + workflows.ClaudeChildUsageBasis
				}
				c := row.Document.Counter
				if row.SourceID != run.ID || row.Key != key || c == nil || c.Profile != "" || c.Scope != "session" || c.CounterBasis != basis || c.InputTokens == nil || *c.InputTokens != 16 || c.OutputTokens == nil || *c.OutputTokens != 3 || c.CostUSD == nil || *c.CostUSD != 0.125 {
					t.Fatal("actual producer highwater lost", row)
				}
			}
			if counters != 1 || invocations != 2 {
				t.Fatal("actual colliding producer rows missing", counters, invocations)
			}
			if err := validateNativeEvidence(capture.rows); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedNativeEvidenceSemanticWhitelist(t *testing.T) {
	reason, evidence := []byte("SECRET_REASON"), []byte("SECRET_EVIDENCE")
	reply := []byte(`{ "secret" : "SECRET_REPLY" }`)
	raw := []byte(`{"failure_class":"execution","unsafe_failure_class":"integrity","failure_generation":2,"failure_acknowledgement":{"request_id":"ack","message_id":"message","execution_generation":2,"reason":"SECRET_REASON","evidence":"SECRET_EVIDENCE","acknowledged_at":"2026-11-28T00:00:00Z"},"server":"external","tool":"lookup","arguments":"SECRET_ARGUMENTS","result":` + string(reply) + `}`)
	d, err := projectNativeDocument(raw, "receipt")
	if err != nil {
		t.Fatal(err)
	}
	if d.Failure != "execution" || d.UnsafeFailure != "integrity" || d.FailureGeneration != 2 || d.Acknowledgement == nil || d.Acknowledgement.Message != "message" || d.Acknowledgement.Generation != 2 || d.Acknowledgement.ReasonSHA != fmt.Sprintf("%x", sha256.Sum256(reason)) || d.Acknowledgement.EvidenceSHA != fmt.Sprintf("%x", sha256.Sum256(evidence)) || d.Server != "external" || d.Tool != "lookup" || d.ReplySHA != fmt.Sprintf("%x", sha256.Sum256(reply)) {
		t.Fatal("typed semantic producer missing", d)
	}
	encoded, err := json.Marshal(d)
	if err != nil || strings.Contains(string(encoded), "SECRET_") {
		t.Fatal("semantic payload escaped", err)
	}
	d, err = projectNativeDocument([]byte(`{"failure_class":"SECRET_FAILURE","unsafe_failure_class":"SECRET_UNSAFE","server":"SECRET_SERVER","tool":"SECRET_TOOL"}`), "receipt")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(d)
	if err != nil || strings.Contains(string(encoded), "SECRET_") || d.Failure != "other" || d.FailureSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_FAILURE"))) || d.UnsafeFailure != "other" || d.UnsafeFailureSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_UNSAFE"))) || d.Server != "other" || d.ServerSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_SERVER"))) || d.Tool != "other" || d.ToolSHA != fmt.Sprintf("%x", sha256.Sum256([]byte("SECRET_TOOL"))) || d.Acknowledgement != nil || d.ReplySHA != "" {
		t.Fatal("unknown semantics not hash bounded", err)
	}
	t.Run("empty-values", func(t *testing.T) {
		empty, e := projectNativeDocument([]byte(`{"failure_acknowledgement":{"reason":"","evidence":""},"result":""}`), "receipt")
		if e != nil {
			t.Fatal(e)
		}
		if empty.Acknowledgement == nil || empty.Acknowledgement.ReasonSHA != fmt.Sprintf("%x", sha256.Sum256(nil)) || empty.Acknowledgement.EvidenceSHA != fmt.Sprintf("%x", sha256.Sum256(nil)) || empty.ReplySHA != fmt.Sprintf("%x", sha256.Sum256([]byte(`""`))) {
			t.Fatal("empty values lost exact digests", empty)
		}
	})
	// Absence remains absence; no synthetic acknowledgement or successful class.
	d, err = projectNativeDocument([]byte(`{"status":"failed"}`), "message")
	if err != nil || d.Acknowledgement != nil || d.Failure != "" || d.UnsafeFailure != "" {
		t.Fatal("missing semantic value invented", err)
	}
}

// This runner is entirely in-process. It exercises scheduler restart and
// durable session/allowance ownership without SDK/native/provider processes.
type nativeEvidenceRestartRunner struct {
	sessions    []string
	blockedJoin string
}

func (*nativeEvidenceRestartRunner) Capabilities(string) (workflows.ProviderCapabilities, error) {
	return workflows.ProviderCapabilities{Sessions: true, Resume: true, ManagedPolicy: true}, nil
}
func (r *nativeEvidenceRestartRunner) RunTurn(ctx context.Context, req workflows.SessionRequest, _ func(workflows.ProviderEvent)) (workflows.SessionResult, error) {
	if r.blockedJoin != "" {
		<-ctx.Done()
		if err := os.WriteFile(r.blockedJoin, []byte("worker observed cancellation"), 0600); err != nil {
			return workflows.SessionResult{}, err
		}
		select {} // Only the owned child's local deadline contains this fault.
	}
	r.sessions = append(r.sessions, req.SessionID)
	return workflows.SessionResult{SessionID: "same-actual-session", Status: workflows.RunStatusSucceeded, Outputs: map[string]any{"text": "owned fake", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}}, nil
}
func TestManagedNativeEvidenceIdleServeCheckpointRestart(t *testing.T) {
	const selector = "-test.run=^TestManagedNativeEvidenceIdleServeCheckpointRestart$"
	// Keep a child runtime timer live beyond the authoritative parent deadline.
	const childTimeout = "-test.timeout=20s"
	if len(os.Args) != 7 || os.Args[1] != selector || os.Args[2] != "-test.v=true" || os.Args[3] != childTimeout || os.Args[4] != "--" {
		for _, mode := range []string{"restart", "blocked-shutdown"} {
			t.Run(mode, func(t *testing.T) {
				root := t.TempDir()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				command := exec.CommandContext(ctx, os.Args[0], selector, "-test.v=true", childTimeout, "--", mode, root)
				command.Env = append(os.Environ(), "TMPDIR="+root, "TMP="+root, "TEMP="+root)
				command.WaitDelay = time.Second
				killed := make(chan error, 1)
				command.Cancel = func() error {
					err := command.Process.Kill()
					killed <- err
					return err
				}
				// The child starts no processes. CombinedOutput kills on deadline and
				// actually Waits before this parent's fixture-root cleanup can run.
				output, err := command.CombinedOutput()
				if command.Process == nil || command.ProcessState == nil {
					t.Fatal("owned fixture did not complete its process wait", err)
				}
				if mode == "blocked-shutdown" {
					select {
					case killErr := <-killed:
						if killErr != nil {
							t.Fatal("parent could not terminate its blocked fixture", killErr)
						}
					default:
						t.Fatal("blocked fixture exited before parent deadline termination")
					}
					marker, readErr := os.ReadFile(filepath.Join(root, "blocked-join"))
					if !errors.Is(ctx.Err(), context.DeadlineExceeded) || err == nil || readErr != nil || string(marker) != "worker observed cancellation" || !strings.Contains(string(output), "managed fixture Serve join overdue after 1s") {
						t.Fatalf("blocked worker did not exercise bounded join containment: context=%v wait=%v marker=%q read=%v\n%s", ctx.Err(), err, marker, readErr, output)
					}
				} else if ctx.Err() != nil || err != nil {
					t.Fatalf("scheduler fixture failed: context=%v wait=%v\n%s", ctx.Err(), err, output)
				}
			})
		}
		return
	}
	mode, root := os.Args[5], os.Args[6]
	if mode != "restart" && mode != "blocked-shutdown" {
		t.Fatal("unknown owned scheduler fixture mode", mode)
	}
	store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	run := &workflows.Run{ID: "same-owner-checkpoints", Status: workflows.RunStatusQueued, Version: 1, Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	run.Status = workflows.RunStatusRunning
	if err = store.Claim(t.Context(), run, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	owner, generation := run.Owner, run.Generation
	runner := &nativeEvidenceRestartRunner{}
	if mode == "blocked-shutdown" {
		runner.blockedJoin = filepath.Join(root, "blocked-join")
	}
	pool := &workflows.Capacity{Slots: make(chan struct{}, 1)}
	manager := &workflows.WorkerManager{Store: store, Capacity: pool, Factory: func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
		return runner, []string{}, nil, nil
	}}
	if err = manager.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	worker, err := manager.Spawn(t.Context(), workflows.WorkerSpec{RunID: run.ID, Role: "fixture", Turns: 2})
	if err != nil {
		t.Fatal(err)
	}
	collector := newManagedNativeEvidence(t, root)
	defer managedNativeCollectors.Delete(root)
	execute := func(request string) workflows.WorkerMessage {
		t.Helper()
		message, err := manager.Send(t.Context(), run.ID, worker.ID, request, "owned fake")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		serveCtx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); manager.Serve(serveCtx) }()
		// Success/assertion paths join Serve; a stuck join is contained by the
		// owning parent's local deadline and actual child Wait before root cleanup.
		defer func() { stop(); _ = managedFixtureJoin(done, time.Second, func(err error) { t.Error(err) }) }()
		var saved workflows.WorkerMessage
		for ctx.Err() == nil {
			messages, err := manager.Messages(ctx, run.ID, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range messages {
				if m.ID == message.ID && m.Status == workflows.RunStatusSucceeded {
					saved = m
				}
			}
			if saved.ID != "" {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Millisecond):
			}
		}
		if saved.ID == "" {
			t.Fatal("fake original did not complete", ctx.Err())
		}
		return saved
	}
	first := execute("first") // execute's defer actually joins before returning.
	collector.observe("first-joined", store, run.ID)
	before, err := manager.Get(t.Context(), run.ID, worker.ID)
	if err != nil || before.Remaining != 1 || len(runner.sessions) != 1 || first.Result.SessionID != "same-actual-session" {
		t.Fatal("first checkpoint ownership", before, err)
	}
	// An idle snapshot alone must neither consume a turn nor dispatch a request.
	collector.observe("idle-joined", store, run.ID)
	if len(runner.sessions) != 1 || len(pool.Slots) != 0 {
		t.Fatal("checkpoint dispatched work or retained a slot")
	}
	second := execute("second")
	collector.observe("second-joined", store, run.ID)
	after, err := manager.Get(t.Context(), run.ID, worker.ID)
	savedRun, _, loadErr := store.Load(t.Context(), run.ID)
	if err != nil || loadErr != nil || after.ID != before.ID || after.TaskTurns != before.TaskTurns || after.Remaining != 0 || second.ID == first.ID || second.Result.SessionID != first.Result.SessionID || len(runner.sessions) != 2 || runner.sessions[0] != "" || runner.sessions[1] != first.Result.SessionID || savedRun.Owner != owner || savedRun.Generation != generation || manager.Capacity != pool {
		t.Fatal("scheduler restart changed original owner/session/admission", after, err, loadErr)
	}
	if collector.err != nil {
		t.Fatal(collector.err)
	}
	if err = validateNativeEvidence(collector.rows); err != nil {
		t.Fatal(err)
	}
}
