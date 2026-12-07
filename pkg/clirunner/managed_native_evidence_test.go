package clirunner

// Test-only projections: the production protocol, authority and raw fixture rows
// are unchanged. Only typed projections are emitted; raw bytes never become artifact fields.
import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

const nativeEvidenceRows = 4096
const nativeEvidenceBytes = 8 << 20

type nativeEvidenceUsage struct {
	Input         *int64 `json:"input_tokens,omitempty"`
	Output        *int64 `json:"output_tokens,omitempty"`
	Cached        *int64 `json:"cached_input_tokens,omitempty"`
	CacheRead     *int64 `json:"cache_read_input_tokens,omitempty"`
	CacheCreation *int64 `json:"cache_creation_input_tokens,omitempty"`
	Total         *int64 `json:"total_tokens,omitempty"`
}
type nativeEvidenceResult struct {
	Session         string `json:"session_id"`
	Status          string `json:"status"`
	ProviderStatus  string `json:"provider_status,omitempty"`
	ProviderVersion string `json:"provider_version,omitempty"`
	Outputs         struct {
		Usage      nativeEvidenceUsage `json:"usage"`
		Cost       *float64            `json:"cost_usd,omitempty"`
		Incomplete bool                `json:"usage_incomplete"`
	} `json:"outputs"`
}
type nativeEvidenceProof struct {
	Response string `json:"response_id"`
	Digest   string `json:"witness_sha256,omitempty"`
	Session  string `json:"session_id"`
	Turn     string `json:"turn_id"`
	Policy   string `json:"policy_id,omitempty"`
	Build    string `json:"build_id,omitempty"`
	Model    string `json:"model,omitempty"`
}

// Original admission retains selected identity, hash, allowance and timing metadata.
// The original Attempt is projected rather than embedded wholesale.
type nativeEvidenceOriginalAdmission struct {
	Worker   string    `json:"worker_id,omitempty"`
	Message  string    `json:"message_id"`
	Started  time.Time `json:"started_at"`
	Boundary string    `json:"boundary_sha256"`
	Ceiling  *int      `json:"remaining_ceiling"`
	Task     *struct {
		Attempt struct {
			ID          string    `json:"id"`
			Run         string    `json:"run_id"`
			Job         string    `json:"job_id"`
			Step        string    `json:"step_id"`
			Iteration   int       `json:"iteration"`
			Number      int       `json:"number"`
			Started     time.Time `json:"started_at"`
			Fingerprint string    `json:"input_fingerprint"`
			TaskAttempt string    `json:"task_attempt_id,omitempty"`
		} `json:"attempt"`
		Parent          string    `json:"parent_id"`
		ConversationSHA string    `json:"conversation_sha256"`
		PersistedSHA    string    `json:"persisted_conversation_sha256"`
		Deadline        time.Time `json:"deadline"`
	} `json:"task,omitempty"`
}
type nativeEvidenceSessionCounter struct {
	workflows.UsageObservation
	Profile    string   `json:"profile,omitempty"`
	Model      string   `json:"model,omitempty"`
	Session    string   `json:"session_id,omitempty"`
	Invocation string   `json:"invocation_id,omitempty"`
	Receipt    string   `json:"receipt,omitempty"`
	TotalUSD   *float64 `json:"total_usd,omitempty"`
}
type nativeEvidenceAcknowledgement struct {
	Request     string    `json:"request_id"`
	Message     string    `json:"message_id"`
	Generation  int64     `json:"execution_generation"`
	At          time.Time `json:"acknowledged_at"`
	ReasonSHA   string    `json:"reason_sha256"`
	EvidenceSHA string    `json:"evidence_sha256"`
}
type nativeEvidenceTableCount struct {
	Kind string `json:"kind"`
	Rows int    `json:"rows"`
}
type nativeEvidenceDocument struct {
	workflows.UsageIdentity
	workflows.UsageObservation
	Counter           *nativeEvidenceSessionCounter  `json:"session_counter,omitempty"`
	Failure           string                         `json:"failure_class,omitempty"`
	FailureSHA        string                         `json:"failure_class_sha256,omitempty"`
	UnsafeFailure     string                         `json:"unsafe_failure_class,omitempty"`
	UnsafeFailureSHA  string                         `json:"unsafe_failure_class_sha256,omitempty"`
	FailureGeneration int64                          `json:"failure_generation,omitempty"`
	Acknowledgement   *nativeEvidenceAcknowledgement `json:"failure_acknowledgement,omitempty"`
	Server            string                         `json:"server_class,omitempty"`
	ServerSHA         string                         `json:"server_sha256,omitempty"`
	Tool              string                         `json:"tool_class,omitempty"`
	ToolSHA           string                         `json:"tool_sha256,omitempty"`
	ID                string                         `json:"id,omitempty"`
	Run               string                         `json:"run_id,omitempty"`
	Worker            string                         `json:"worker_id,omitempty"`
	Step              string                         `json:"step_id,omitempty"`
	Request           string                         `json:"request_id,omitempty"`
	Generation        int64                          `json:"execution_generation,omitempty"`
	Status            string                         `json:"status,omitempty"`
	Started           time.Time                      `json:"started_at,omitempty"`
	Remaining         *int                           `json:"remaining_turns,omitempty"`
	TaskTurns         *int                           `json:"task_turns,omitempty"`
	Repair            bool                           `json:"repair_only,omitempty"`
	Result            *nativeEvidenceResult          `json:"result,omitempty"`
	Conversation      *nativeEvidenceConversation    `json:"conversation,omitempty"`
	Call              string                         `json:"call_id,omitempty"`
	Fingerprint       string                         `json:"argument_fingerprint,omitempty"`
	ReplySHA          string                         `json:"reply_sha256,omitempty"`
	Logical           string                         `json:"logical_invocation_id,omitempty"`
	Cleanup           string                         `json:"cleanup_state,omitempty"`
	Container         *struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		LabelsSHA string `json:"labels_sha256"`
	} `json:"container,omitempty"`
	Batch     *nativeEvidenceBatch `json:"managed_codex_batch,omitempty"`
	Witness   *nativeEvidenceProof `json:"managed_codex_witness,omitempty"`
	Admission *struct {
		Invocation string                           `json:"invocation_id"`
		Session    string                           `json:"session_id,omitempty"`
		Turn       string                           `json:"turn_id,omitempty"`
		Generation int64                            `json:"original_generation"`
		State      string                           `json:"state"`
		Run        string                           `json:"run_id"`
		Build      string                           `json:"build_id"`
		Policy     string                           `json:"policy_id"`
		Model      string                           `json:"model"`
		Original   *nativeEvidenceOriginalAdmission `json:"admission,omitempty"`
	} `json:"managed_codex_admission,omitempty"`
	Recovery *struct {
		State          string                           `json:"state"`
		Generation     int64                            `json:"original_generation"`
		LastGeneration int64                            `json:"last_generation"`
		Witness        string                           `json:"witness_sha256"`
		TerminalSHA    string                           `json:"terminal_sha256"`
		Terminal       *nativeEvidenceResult            `json:"terminal,omitempty"`
		Batch          *nativeEvidenceBatch             `json:"batch"`
		Original       *nativeEvidenceOriginalAdmission `json:"original_admission,omitempty"`
	} `json:"managed_codex_recovery,omitempty"`
	SDK *struct {
		Invocation     string                           `json:"invocation_id"`
		Generation     int64                            `json:"generation"`
		LastGeneration int64                            `json:"last_generation,omitempty"`
		Session        string                           `json:"session_id,omitempty"`
		State          string                           `json:"state"`
		TerminalSHA    string                           `json:"terminal_sha256,omitempty"`
		Terminal       *nativeEvidenceResult            `json:"terminal,omitempty"`
		Original       *nativeEvidenceOriginalAdmission `json:"original_admission,omitempty"`
		Profile        string                           `json:"profile"`
		Model          string                           `json:"model"`
		RequestedModel string                           `json:"requested_model"`
		ModelBound     bool                             `json:"model_bound"`
	} `json:"managed_sdk_attempt,omitempty"`
}
type nativeEvidenceBatch struct {
	Thread     string   `json:"threadId"`
	Turn       string   `json:"turnId"`
	Invocation string   `json:"invocationId"`
	Response   string   `json:"responseId"`
	Batch      string   `json:"batchId"`
	Calls      []string `json:"callIds"`
}
type nativeEvidenceRow struct {
	Version         int                         `json:"version"`
	Case            string                      `json:"case"`
	Sequence        int                         `json:"sequence"`
	Kind            string                      `json:"kind"`
	Phase           string                      `json:"phase,omitempty"`
	SourceID        string                      `json:"source_id,omitempty"`
	Key             string                      `json:"key,omitempty"`
	Run             string                      `json:"run_id,omitempty"`
	Invocation      string                      `json:"logical_invocation,omitempty"`
	ParentWorker    string                      `json:"parent_worker_id,omitempty"`
	BindingLogical  string                      `json:"binding_logical_invocation,omitempty"`
	OwnerSHA        string                      `json:"binding_owner_sha256,omitempty"`
	Image           string                      `json:"source_image,omitempty"`
	Generation      int64                       `json:"generation,omitempty"`
	Provider        string                      `json:"provider,omitempty"`
	IncomingSession string                      `json:"incoming_session,omitempty"`
	Repair          bool                        `json:"repair_only"`
	Result          *nativeEvidenceResult       `json:"actual_result,omitempty"`
	Document        *nativeEvidenceDocument     `json:"store_projection,omitempty"`
	API             *nativeEvidenceAPI          `json:"api,omitempty"`
	Native          *nativeEvidenceFrame        `json:"native_projection,omitempty"`
	SHA             string                      `json:"source_sha256,omitempty"`
	Line            int                         `json:"source_line,omitempty"`
	Error           bool                        `json:"returned_error,omitempty"`
	Summary         *workflows.UsageSummary     `json:"actual_usage_summary,omitempty"`
	Conversation    *nativeEvidenceConversation `json:"conversation,omitempty"`
	Coverage        *nativeEvidenceCoverage     `json:"observed_coverage,omitempty"`
	Tables          []nativeEvidenceTableCount  `json:"queried_tables,omitempty"`
	SDKUUID         string                      `json:"sdk_native_turn_result_uuid,omitempty"`
}
type nativeEvidenceCoverage struct{ RunnerReturns, ActualSessions, APIRequests, APICompleted, HistoryFileSnapshots int }
type nativeEvidenceConversation struct {
	Calls, Turns, MaxCalls, Messages, MaxMessages int
	Finished                                      bool
	Deliveries                                    []nativeEvidenceDelivery
	Deadline                                      time.Time
	Sessions                                      []struct{ Role, Session string }
	Receipts                                      []struct{ Call, Fingerprint, ReplySHA string }
}
type nativeEvidenceDelivery struct{ Location, ID, From, To string }
type nativeEvidenceAPI struct {
	Ordinal      int                 `json:"observed_request_ordinal"`
	Model        string              `json:"observed_model,omitempty"`
	Path         string              `json:"path_class"`
	Status       int                 `json:"http_status"`
	Disconnected bool                `json:"disconnected"`
	Responses    []string            `json:"actual_response_ids"`
	Calls        []string            `json:"actual_call_ids,omitempty"`
	Completed    bool                `json:"completed"`
	Usage        nativeEvidenceUsage `json:"emitted_usage"`
}

// Native JSONL fields only. Text, arguments, authority epochs and token values
// have no destination field. The original line/file hashes bind the projection.
type nativeEvidenceFrame struct {
	Type     string               `json:"type,omitempty"`
	ID       string               `json:"id,omitempty"`
	Session  string               `json:"session_id,omitempty"`
	Thread   string               `json:"thread_id,omitempty"`
	Turn     string               `json:"turn_id,omitempty"`
	Call     string               `json:"call_id,omitempty"`
	Response string               `json:"response_id,omitempty"`
	Usage    nativeEvidenceUsage  `json:"usage"`
	Batch    *nativeEvidenceBatch `json:"batch,omitempty"`
	Info     *struct {
		Total nativeEvidenceUsage `json:"total_token_usage"`
		Last  nativeEvidenceUsage `json:"last_token_usage"`
	} `json:"info,omitempty"`
}
type managedNativeEvidence struct {
	t        *testing.T
	root     string
	mu       sync.Mutex
	handlers *sync.Cond
	rows     []nativeEvidenceRow
	bytes    int
	active   int
	ordinal  int
	err      error
	closed   bool
}

var managedNativeCollectors sync.Map

func newManagedNativeEvidence(t *testing.T, root string) *managedNativeEvidence {
	t.Helper()
	c := &managedNativeEvidence{t: t, root: root}
	c.handlers = sync.NewCond(&c.mu)
	if _, loaded := managedNativeCollectors.LoadOrStore(root, c); loaded {
		t.Fatal("duplicate native evidence workspace")
	}
	return c
}
func nativeEvidenceHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func (c *managedNativeEvidence) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Keep the first capture failure; callers may pass the same error again.
	if c.err == nil {
		c.err = err
	}
}
func (c *managedNativeEvidence) add(row nativeEvidenceRow) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("native evidence added after collector close")
	}
	row.Version = 1
	row.Case = c.t.Name()
	row.Sequence = len(c.rows) + 1
	raw, err := json.Marshal(row)
	if err != nil || len(raw) > 16<<10 || len(c.rows) >= nativeEvidenceRows || c.bytes+len(raw) > nativeEvidenceBytes {
		return errors.New("native evidence serialization or bound failure")
	}
	c.rows = append(c.rows, row)
	c.bytes += len(raw)
	return nil
}
func captureManagedNativeTurn(ctx context.Context, runner *Runner, req workflows.SessionRequest, result workflows.SessionResult, returned error) error {
	value, ok := managedNativeCollectors.Load(runner.Workspace)
	if !ok {
		return errors.New("native evidence collector missing")
	}
	c := value.(*managedNativeEvidence)
	safe, err := projectNativeResult(result)
	if err != nil {
		return err
	}
	agent := runner.Config.Agents[req.AgentID]
	row := nativeEvidenceRow{Provider: agent.Provider, Image: agent.Execution.Image, ParentWorker: req.ParentWorkerID, Kind: "native-result", Run: req.RunID, Invocation: req.InvocationID, IncomingSession: req.SessionID, Repair: req.RepairOnly, Result: &safe, Error: returned != nil}
	if b, ok := runtimeexec.BindingFrom(ctx); ok {
		row.Generation = b.Generation
		row.BindingLogical = b.LogicalID
		row.OwnerSHA = nativeEvidenceHash([]byte(b.Owner))
	}
	if agent.Provider == "claude-sdk" || strings.Contains(safe.ProviderVersion, "claude-agent-sdk") {
		row.SDKUUID = "unavailable: current bridge source API exposes no native turn/result UUID"
	}
	if returned == nil && safe.Status == workflows.RunStatusSucceeded && safe.Session == "" {
		return errors.New("successful native result missing actual session")
	}
	raw, err := json.Marshal(result)
	if err != nil || len(raw) > 16<<20 {
		return errors.New("native result digest failed or exceeded bound")
	}
	row.SHA = nativeEvidenceHash(raw)
	if err = c.add(row); err != nil {
		return err
	}
	return nil // File snapshots use the separate checkpoint/finish paths.
}

func projectNativeResult(result workflows.SessionResult) (nativeEvidenceResult, error) {
	safe := nativeEvidenceResult{Session: result.SessionID, Status: result.Status, ProviderStatus: result.ProviderStatus, ProviderVersion: result.ProviderVersion}
	for key, destination := range map[string]any{"usage": &safe.Outputs.Usage, "cost_usd": &safe.Outputs.Cost, "usage_incomplete": &safe.Outputs.Incomplete} {
		if value, ok := result.Outputs[key]; ok {
			raw, err := json.Marshal(value)
			if err != nil {
				return safe, err
			}
			if err = json.Unmarshal(raw, destination); err != nil {
				return safe, err
			}
		}
	}
	return safe, nil
}
func projectNativeDocument(raw []byte, kind string) (*nativeEvidenceDocument, error) {
	// Result is arbitrary JSON for a tool receipt; only its digest is retained.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("native store record is not an object")
	}
	reply := fields["result"]
	if kind == "receipt" {
		delete(fields, "result")
	}
	if kind == "attempt" {
		delete(fields, "conversation")
	}
	clean, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	var document nativeEvidenceDocument
	if err = json.Unmarshal(clean, &document); err != nil {
		return nil, err
	}
	if kind == "session-counter" {
		document = nativeEvidenceDocument{Counter: &nativeEvidenceSessionCounter{}}
		if err = json.Unmarshal(raw, document.Counter); err != nil {
			return nil, err
		}
	}
	// Free-form semantic labels and acknowledgement prose never pass through.
	var semantics struct {
		Failure string `json:"failure_class"`
		Unsafe  string `json:"unsafe_failure_class"`
		Server  string `json:"server"`
		Tool    string `json:"tool"`
		Ack     *struct {
			Request    string    `json:"request_id"`
			Message    string    `json:"message_id"`
			Generation int64     `json:"execution_generation"`
			At         time.Time `json:"acknowledged_at"`
			Reason     string    `json:"reason"`
			Evidence   string    `json:"evidence"`
		} `json:"failure_acknowledgement"`
	}
	if err = json.Unmarshal(raw, &semantics); err != nil {
		return nil, err
	}
	document.Failure, document.FailureSHA = nativeEvidenceClass(semantics.Failure, "storage iteration_blocked action_integrity needs_attention prerequisite timeout canceled provider_failure usage_exhausted authentication integration schema limit command execution")
	document.UnsafeFailure, document.UnsafeFailureSHA = nativeEvidenceClass(semantics.Unsafe, "integrity")
	document.Server, document.ServerSHA = nativeEvidenceClass(semantics.Server, "engine fixture external workflow-conversation")
	document.Tool, document.ToolSHA = nativeEvidenceClass(semantics.Tool, "worker_spawn worker_wait a b lookup send finish")
	if a := semantics.Ack; a != nil {
		document.Acknowledgement = &nativeEvidenceAcknowledgement{Request: a.Request, Message: a.Message, Generation: a.Generation, At: a.At, ReasonSHA: nativeEvidenceHash([]byte(a.Reason)), EvidenceSHA: nativeEvidenceHash([]byte(a.Evidence))}
	}
	if kind == "attempt" {
		var attempt struct {
			Conversation *workflows.ConversationState `json:"conversation"`
		}
		if err = json.Unmarshal(raw, &attempt); err != nil {
			return nil, err
		}
		document.Conversation = projectNativeConversation(attempt.Conversation)
	}
	if document.Container != nil {
		var envelope struct {
			Container struct {
				Labels json.RawMessage `json:"labels"`
			} `json:"container"`
		}
		if err = json.Unmarshal(raw, &envelope); err != nil {
			return nil, err
		}
		document.Container.LabelsSHA = nativeEvidenceHash(envelope.Container.Labels)
	}
	if kind == "receipt" && len(reply) > 0 {
		document.ReplySHA = nativeEvidenceHash(reply)
	}
	return &document, nil
}
func nativeEvidenceClass(value, allowed string) (string, string) {
	if value == "" {
		return "", ""
	}
	for _, item := range strings.Fields(allowed) {
		if value == item {
			return value, ""
		}
	}
	return "other", nativeEvidenceHash([]byte(value))
}

func (c *managedNativeEvidence) joinHandlers() {
	c.mu.Lock()
	for c.active > 0 {
		c.handlers.Wait()
	}
	c.mu.Unlock()
}
func (c *managedNativeEvidence) checkpoint(phase string) {
	c.t.Helper()
	c.joinHandlers()
	c.fail(c.snapshot(phase))
	c.fail(c.nativeHistory(phase))
}
func (c *managedNativeEvidence) usage(run string, report workflows.UsageReport) {
	c.usageAt("", run, report)
}
func (c *managedNativeEvidence) usageAt(phase, run string, report workflows.UsageReport) {
	c.fail(c.add(nativeEvidenceRow{Kind: "usage-summary", Phase: phase, Run: run, Summary: &report.Summary}))
}

// The caller must have actually joined its provider/scheduler before observe.
// The five-second metadata read does not extend a provider execution budget.
func (c *managedNativeEvidence) observe(phase string, store *workflows.SQLiteStore, run string) {
	c.t.Helper()
	c.checkpoint(phase)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report, err := store.Usage(ctx, run)
	if err != nil {
		c.fail(err)
		return
	}
	c.usageAt(phase, run, report)
}
func projectNativeConversation(state *workflows.ConversationState) *nativeEvidenceConversation {
	if state == nil {
		return nil
	}
	safe := &nativeEvidenceConversation{Calls: state.Calls, Turns: state.Turns, MaxCalls: state.MaxCalls, Messages: state.Messages, MaxMessages: state.MaxMessages, Finished: state.Finished, Deadline: state.Deadline}
	for _, delivery := range state.Transcript {
		safe.Deliveries = append(safe.Deliveries, nativeEvidenceDelivery{"transcript", delivery.ID, delivery.From, delivery.To})
	}
	for _, delivery := range state.Queue {
		safe.Deliveries = append(safe.Deliveries, nativeEvidenceDelivery{"queue", delivery.ID, delivery.From, delivery.To})
	}
	if delivery := state.Active; delivery != nil {
		safe.Deliveries = append(safe.Deliveries, nativeEvidenceDelivery{"active", delivery.ID, delivery.From, delivery.To})
	}
	keys := make([]string, 0, len(state.Sessions))
	for key := range state.Sessions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		safe.Sessions = append(safe.Sessions, struct{ Role, Session string }{key, state.Sessions[key]})
	}
	keys = keys[:0]
	for key := range state.Receipts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		receipt := state.Receipts[key]
		safe.Receipts = append(safe.Receipts, struct{ Call, Fingerprint, ReplySHA string }{key, receipt.Fingerprint, nativeEvidenceHash(receipt.Reply)})
	}
	return safe
}
func (c *managedNativeEvidence) conversation(state *workflows.ConversationState) {
	safe := projectNativeConversation(state)
	if safe == nil {
		c.fail(errors.New("missing actual conversation state"))
		return
	}
	c.fail(c.add(nativeEvidenceRow{Kind: "conversation", Conversation: safe}))
}

type nativeEvidenceRunner struct{ *Runner }

func (r *nativeEvidenceRunner) RunTurn(ctx context.Context, req workflows.SessionRequest, emit func(workflows.ProviderEvent)) (workflows.SessionResult, error) {
	return managedFixtureRunTurn(ctx, r.Runner, req, emit)
}

// Transparent fixture-local observation. Body/headers are never retained in
// records; bounded bytes are decoded into an explicit whitelist then discarded.
type nativeEvidenceBuffer struct {
	bytes.Buffer
	overflow bool
}

func (b *nativeEvidenceBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 4<<20 {
		b.overflow = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

type nativeEvidenceWriter struct {
	http.ResponseWriter
	body         nativeEvidenceBuffer
	status       int
	disconnected bool
	hijacked     bool
}

func (w *nativeEvidenceWriter) Write(p []byte) (int, error) {
	if w.status == 0 && !w.hijacked {
		w.status = 200
	}
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.disconnected = true
	}
	_, _ = w.body.Write(p[:n])
	return n, err
}
func (w *nativeEvidenceWriter) WriteHeader(code int) {
	if w.status == 0 && !w.hijacked && (code < 100 || code >= 200 || code == 101) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *nativeEvidenceWriter) Flush() {
	if w.status == 0 && !w.hijacked {
		w.status = 200
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *nativeEvidenceWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffer, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.disconnected, w.hijacked = true, true
	}
	return conn, buffer, err
}
func (c *managedNativeEvidence) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.active++
		c.ordinal++
		ordinal := c.ordinal
		c.mu.Unlock()
		defer func() { c.mu.Lock(); c.active--; c.handlers.Broadcast(); c.mu.Unlock() }()
		var input nativeEvidenceBuffer
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(r.Body, &input), r.Body}
		out := &nativeEvidenceWriter{ResponseWriter: w}
		next.ServeHTTP(out, r)
		if out.status == 0 && !out.hijacked {
			out.status = http.StatusOK
		}
		if input.overflow || out.body.overflow {
			c.fail(errors.New("native API evidence exceeded byte bound"))
			return
		}
		row, err := nativeAPIProjection(ordinal, r.URL.Path, input.Bytes(), out.body.Bytes(), out.status, out.disconnected)
		if err != nil {
			c.fail(err)
			return
		}
		c.fail(c.add(nativeEvidenceRow{Kind: "fake-api", API: &row}))
	})
}
func nativeAPIProjection(ordinal int, path string, input, output []byte, status int, disconnected bool) (nativeEvidenceAPI, error) {
	row := nativeEvidenceAPI{Ordinal: ordinal, Status: status, Disconnected: disconnected, Path: "auxiliary"}
	if strings.HasSuffix(path, "/responses") {
		row.Path = "responses"
	} else if strings.HasSuffix(path, "/messages") {
		row.Path = "messages"
	} else {
		return row, nil
	}
	var request struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(input, &request); err != nil {
		return row, errors.New("native API request projection truncated")
	}
	row.Model = request.Model
	scanner := bufio.NewScanner(bytes.NewReader(output))
	scanner.Buffer(make([]byte, 4096), 4<<20)
	seen := map[string]bool{}
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		line = bytes.TrimPrefix(line, []byte("data: "))
		if bytes.Equal(line, []byte("[DONE]")) {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Response struct {
				ID    string              `json:"id"`
				Usage nativeEvidenceUsage `json:"usage"`
			} `json:"response"`
			Message struct {
				ID    string              `json:"id"`
				Usage nativeEvidenceUsage `json:"usage"`
			} `json:"message"`
			Item struct {
				Call string `json:"call_id"`
			} `json:"item"`
			Block struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content_block"`
			Usage nativeEvidenceUsage `json:"usage"`
		}
		if json.Unmarshal(line, &event) != nil {
			return row, errors.New("native API response projection truncated")
		}
		for _, id := range []string{event.Response.ID, event.Message.ID} {
			if id != "" && !seen[id] {
				row.Responses = append(row.Responses, id)
				seen[id] = true
			}
		}
		if event.Item.Call != "" {
			row.Calls = append(row.Calls, event.Item.Call)
		}
		if event.Block.Type == "tool_use" && event.Block.ID != "" {
			row.Calls = append(row.Calls, event.Block.ID)
		}
		if event.Type == "response.completed" {
			row.Completed = true
			row.Usage = event.Response.Usage
		}
		if event.Type == "message_start" {
			row.Usage = event.Message.Usage
		}
		if event.Type == "message_delta" && event.Usage.Output != nil {
			row.Usage.Output = event.Usage.Output
		}
		if event.Type == "message_stop" {
			row.Completed = true
		}
	}
	return row, scanner.Err()
}

// Only this disposable fixture's database is opened, readonly. Unknown JSON
// properties are discarded by nativeEvidenceDocument, not copied to an artifact.
func (c *managedNativeEvidence) snapshot(phase string) (returned error) {
	file := filepath.Join(c.root, "state", "state.db")
	if _, err := os.Stat(file); err != nil {
		return err
	}
	uri := (&url.URL{Scheme: "file", Path: file}).String() + "?mode=ro"
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer func() { returned = errors.Join(returned, db.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queries := []struct{ kind, query string }{
		{"usage-invocation", "SELECT id,'',record FROM usage_invocations ORDER BY id"},
		{"usage-observation", "SELECT invocation_id,observation_key,record FROM usage_observations ORDER BY invocation_id,observation_key"},
		{"message", "SELECT id,'',record FROM messages ORDER BY id"},
		{"attempt", "SELECT id,'',record FROM attempts ORDER BY id"},
		{"worker", "SELECT id,'',record FROM workers ORDER BY id"},
		{"runtime", "SELECT id,'',record FROM invocations ORDER BY id"},
		{"receipt", "SELECT invocation_id,call_id,record FROM tool_calls ORDER BY invocation_id,call_id"},
		{"session-counter", "SELECT origin_id,scope_key,record FROM usage_session_counters ORDER BY origin_id,scope_key"},
	}
	var counts []nativeEvidenceTableCount
	for _, query := range queries {
		count := nativeEvidenceTableCount{Kind: query.kind}
		rows, err := db.QueryContext(ctx, query.query)
		if err != nil {
			return err
		}
		for rows.Next() {
			count.Rows++
			var id, key string
			var raw []byte
			if err = rows.Scan(&id, &key, &raw); err != nil {
				rows.Close()
				return err
			}
			if len(raw) > 4<<20 {
				rows.Close()
				return errors.New("native store projection exceeded byte bound")
			}
			document, err := projectNativeDocument(raw, query.kind)
			if err != nil {
				rows.Close()
				return err
			}
			if err = c.add(nativeEvidenceRow{Kind: query.kind, Phase: phase, SourceID: id, Key: key, Document: document, SHA: nativeEvidenceHash(raw)}); err != nil {
				rows.Close()
				return err
			}
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil {
			return err
		}
		counts = append(counts, count)
	}
	return c.add(nativeEvidenceRow{Kind: "store-checkpoint", Phase: phase, Tables: counts})
}
func (c *managedNativeEvidence) nativeHistory(phase string) error {
	var total int64
	return filepath.WalkDir(c.root, func(path string, entry os.DirEntry, err error) (returned error) {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<20 {
			return errors.New("native history missing or exceeds bound")
		}
		total += info.Size()
		if total > 64<<20 {
			return errors.New("aggregate native history exceeded bound")
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { returned = errors.Join(returned, file.Close()) }()
		hash := sha256.New()
		scanner := bufio.NewScanner(io.TeeReader(file, hash))
		scanner.Buffer(make([]byte, 4096), 4<<20)
		line := 0
		relative, err := filepath.Rel(c.root, path)
		if err != nil {
			return err
		}
		for scanner.Scan() {
			line++
			raw := scanner.Bytes()
			var envelope struct {
				Type    string              `json:"type"`
				Payload nativeEvidenceFrame `json:"payload"`
			}
			if json.Unmarshal(raw, &envelope) != nil {
				return errors.New("native history projection truncated")
			}
			if envelope.Payload.ID == "" && envelope.Payload.Thread == "" && envelope.Payload.Turn == "" && envelope.Payload.Call == "" && envelope.Payload.Response == "" && envelope.Payload.Batch == nil && envelope.Payload.Info == nil {
				continue
			}
			if err = c.add(nativeEvidenceRow{Kind: "native-history", Phase: phase, SourceID: relative, Key: envelope.Type, Native: &envelope.Payload, Line: line, SHA: nativeEvidenceHash(raw)}); err != nil {
				return err
			}
		}
		if err = scanner.Err(); err != nil {
			return err
		}
		return c.add(nativeEvidenceRow{Kind: "native-history-file", Phase: phase, SourceID: relative, SHA: hex.EncodeToString(hash.Sum(nil)), Line: line})
	})
}
func validateNativeEvidence(rows []nativeEvidenceRow) error {
	if err := validateNativeProducerEvidence(rows); err != nil {
		return err
	}
	apiIDs := map[string]bool{}
	apiCalls := map[string]map[string]bool{}
	ordinals := map[int]bool{}
	admissions := map[string][]*nativeEvidenceDocument{}
	observationKeys := map[string]bool{}
	for _, row := range rows {
		if d := row.Document; d != nil && (d.Witness != nil || d.Admission != nil || d.SDK != nil) && row.SourceID == "" {
			return errors.New("engine evidence missing actual invocation identity")
		}
		if row.API != nil {
			if row.API.Ordinal <= 0 || ordinals[row.API.Ordinal] {
				return errors.New("duplicate or missing API request ordinal")
			}
			ordinals[row.API.Ordinal] = true
			for _, id := range row.API.Responses {
				if id == "" || apiIDs[id] {
					return errors.New("duplicate actual API response identity")
				}
				apiIDs[id] = true
				apiCalls[id] = map[string]bool{}
				for _, call := range row.API.Calls {
					apiCalls[id][call] = true
				}
			}
		}
		if row.Document != nil && row.Document.Admission != nil {
			admissions[row.SourceID] = append(admissions[row.SourceID], row.Document)
		}
		if row.Kind == "usage-observation" {
			key := row.Phase + "/" + row.SourceID + "/" + row.Key
			if observationKeys[key] {
				return errors.New("duplicate observation in one checkpoint")
			}
			observationKeys[key] = true
		}
	}
	for _, row := range rows {
		if row.Document == nil {
			continue
		}
		d := row.Document
		if d.Witness != nil {
			w := d.Witness
			if w.Session == "" || w.Turn == "" || w.Response == "" || len(w.Digest) != 64 || !apiIDs[w.Response] {
				return errors.New("native witness missing actual thread/turn/API response join")
			}
			if d.Batch == nil || d.Batch.Thread != w.Session || d.Batch.Turn != w.Turn || d.Batch.Response != w.Response || d.Batch.Invocation != row.SourceID || d.Batch.Batch == "" {
				return errors.New("foreign or missing native batch identity")
			}
			for _, call := range d.Batch.Calls {
				if !apiCalls[w.Response][call] {
					return errors.New("native batch call lacks actual API identity")
				}
			}
			if len(admissions[row.SourceID]) == 0 {
				return errors.New("native witness lacks original admission checkpoint")
			}
			for _, admission := range admissions[row.SourceID] {
				a := admission.Admission
				if a.Invocation != row.SourceID || a.Generation <= 0 || row.Generation > 0 && a.Generation != row.Generation || a.Session != "" && a.Session != w.Session || a.Turn != "" && a.Turn != w.Turn {
					return errors.New("foreign native admission witness")
				}
			}
		}
		if d.SDK != nil && (d.SDK.Invocation != row.SourceID || d.SDK.Generation <= 0 || (d.SDK.State == "terminal" || d.SDK.State == "settled") && (d.SDK.Session == "" || len(d.SDK.TerminalSHA) != 64 || d.SDK.Terminal == nil || d.SDK.Terminal.Session != d.SDK.Session)) {
			return errors.New("SDK engine terminal identity missing or foreign")
		}
		if strings.HasPrefix(row.Key, "sdk-response:") && !apiIDs[strings.TrimPrefix(row.Key, "sdk-response:")] {
			return errors.New("SDK usage lacks actual API response join")
		}
	}
	return nil
}
func writeNativeEvidence(writer io.Writer, rows []nativeEvidenceRow) error {
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(writer, "managed-native-evidence=%s\n", raw); err != nil {
			return err
		}
	}
	return nil
}
func (c *managedNativeEvidence) finish(closeGateway func()) {
	c.t.Helper()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return
	}
	defer managedNativeCollectors.Delete(c.root)
	closeGateway()   // Stop accepting; hijacked handlers retain our accounting.
	c.joinHandlers() // Actual wrapper completion precedes final source reads.
	c.fail(c.snapshot("joined-final"))
	c.fail(c.nativeHistory("joined-final"))
	coverage := &nativeEvidenceCoverage{}
	c.mu.Lock()
	for _, row := range c.rows {
		if row.Kind == "native-result" {
			coverage.RunnerReturns++
			if row.Result != nil && row.Result.Session != "" {
				coverage.ActualSessions++
			}
		}
		if row.API != nil && row.API.Path != "auxiliary" {
			coverage.APIRequests++
			if row.API.Completed {
				coverage.APICompleted++
			}
		}
		if row.Kind == "native-history-file" {
			coverage.HistoryFileSnapshots++
		}
	}
	c.mu.Unlock()
	c.fail(c.add(nativeEvidenceRow{Kind: "observed-coverage", Coverage: coverage}))
	c.mu.Lock()
	c.closed = true
	rows := append([]nativeEvidenceRow(nil), c.rows...)
	err := c.err
	c.mu.Unlock()
	err = errors.Join(err, validateNativeEvidence(rows))
	var output bytes.Buffer
	err = errors.Join(err, writeNativeEvidence(&output, rows))
	for _, line := range strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n") {
		if line != "" {
			c.t.Log(line)
		}
	}
	if err != nil {
		c.t.Error("native evidence capture failed:", err)
	}
}

// Pure fake controls; these do not run SDK/native/runtime or production gateways.
func TestManagedNativeEvidenceProjectionAndJoins(t *testing.T) {
	input := []byte(`{"model":"fixture","prompt":"SECRET_PROMPT","token":"SECRET_TOKEN"}`)
	api, err := nativeAPIProjection(1, "/responses", input, []byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"response\",\"usage\":{\"input_tokens\":33,\"output_tokens\":9}},\"text\":\"SECRET_OUTPUT\"}\n"), 200, false)
	if err != nil || !api.Completed || api.Usage.Input == nil || *api.Usage.Input != 33 {
		t.Fatal(api, err)
	}
	proof := &nativeEvidenceProof{Response: "response", Session: "actual-thread", Turn: "actual-turn", Digest: strings.Repeat("a", 64)}
	batch := &nativeEvidenceBatch{Thread: proof.Session, Turn: proof.Turn, Response: proof.Response, Invocation: "original", Batch: "batch"}
	rows := []nativeEvidenceRow{{API: &api}, {SourceID: "original", Document: &nativeEvidenceDocument{Witness: proof, Batch: batch}}, evidenceAdmission(t)}
	if err = validateNativeEvidence(rows); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = writeNativeEvidence(&out, rows); err != nil {
		t.Fatal(err)
	}
	for _, sentinel := range []string{"SECRET_PROMPT", "SECRET_TOKEN", "SECRET_OUTPUT"} {
		if strings.Contains(out.String(), sentinel) {
			t.Fatal("unwhitelisted data escaped")
		}
	}
	for _, mode := range []string{"response", "thread", "turn", "digest", "duplicate", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			changed := *proof
			bad := append([]nativeEvidenceRow(nil), rows...)
			bad[1].Document = &nativeEvidenceDocument{Witness: &changed, Batch: batch}
			switch mode {
			case "response":
				changed.Response = "foreign"
			case "thread":
				changed.Session = ""
			case "turn":
				changed.Turn = ""
			case "digest":
				changed.Digest = ""
			case "duplicate":
				bad = append(bad, rows[0])
			case "truncated":
				_, e := nativeAPIProjection(1, "/responses", input, []byte("data: {"), 200, false)
				if e == nil {
					t.Fatal("truncation accepted")
				}
				return
			}
			if validateNativeEvidence(bad) == nil {
				t.Fatal("invalid join accepted")
			}
		})
	}
}
func TestManagedNativeEvidenceFreshSessionAndSDKLimit(t *testing.T) {
	root := t.TempDir()
	collector := newManagedNativeEvidence(t, root)
	defer managedNativeCollectors.Delete(root)
	result := workflows.SessionResult{SessionID: "actual", Status: workflows.RunStatusSucceeded, ProviderVersion: "claude-agent-sdk@0.3.334", Outputs: map[string]any{"text": "SECRET", "usage": map[string]any{"input_tokens": 48, "output_tokens": 15}, "unfiltered": "SECRET"}}
	req := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{RunID: "run", InvocationID: "original", AgentID: "fixture", ParentWorkerID: "parent"}}
	ctx := runtimeexec.WithBinding(t.Context(), runtimeexec.Binding{RunID: "run", LogicalID: "original", Generation: 2, Owner: "SECRET_OWNER"})
	runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"fixture": {Provider: "claude-sdk", Execution: Execution{Image: "sha256:fixture"}}}}}
	if err := captureManagedNativeTurn(ctx, runner, req, result, nil); err != nil {
		t.Fatal(err)
	}
	row := collector.rows[0]
	raw, err := json.Marshal(row)
	if err != nil || row.ParentWorker != "parent" || row.BindingLogical != "original" || row.Generation != 2 || len(row.OwnerSHA) != 64 || row.Image != "sha256:fixture" || row.IncomingSession != "" || row.Result.Session != "actual" || row.Result.Outputs.Usage.Input == nil || *row.Result.Outputs.Usage.Input != 48 || row.SDKUUID == "" || len(row.SHA) != 64 || strings.Contains(string(raw), "SECRET") {
		t.Fatal("actual returned identity/usage or SDK API limit differs", err)
	}
	result.SessionID = ""
	if err = captureManagedNativeTurn(ctx, runner, req, result, nil); err == nil {
		t.Fatal("empty incoming session substituted for missing actual session")
	}
}
func TestManagedNativeEvidenceUnknownAndWriteFailure(t *testing.T) {
	api, err := nativeAPIProjection(1, "/messages", []byte(`{"model":"fixture"}`), nil, 0, true)
	if err != nil || !api.Disconnected || api.Completed || len(api.Responses) != 0 {
		t.Fatal("unknown response invented", api, err)
	}
	if err = writeNativeEvidence(evidenceFailWriter{}, []nativeEvidenceRow{{API: &api}}); err == nil {
		t.Fatal("write failure ignored")
	}
	var bounded nativeEvidenceBuffer
	_, _ = bounded.Write(make([]byte, (4<<20)+1))
	if !bounded.overflow || bounded.Len() != 0 {
		t.Fatal("buffer overflow not diagnosed")
	}
}

type evidenceFailWriter struct{}

func (evidenceFailWriter) Write([]byte) (int, error) {
	return 0, errors.New("owned fake write failure")
}

func TestManagedNativeEvidenceRepairAndChargeProjection(t *testing.T) {
	collector := &managedNativeEvidence{t: t}
	report := workflows.UsageReport{Summary: workflows.UsageSummary{InputTokens: evidenceInt(33), OutputTokens: evidenceInt(9), Invocations: 3, Complete: true}}
	collector.usage("owned-run", report)
	for index, session := range []string{"original", "fresh-repair", "original"} {
		result := workflows.SessionResult{SessionID: session, Status: workflows.RunStatusSucceeded, Outputs: map[string]any{"usage": map[string]any{"input_tokens": 11, "output_tokens": 3}, "text": "SECRET_OUTPUT"}}
		safe, err := projectNativeResult(result)
		if err != nil {
			t.Fatal(err)
		}
		collector.fail(collector.add(nativeEvidenceRow{Kind: "native-result", Invocation: fmt.Sprint(index), Repair: index == 1, Result: &safe}))
	}
	if collector.err != nil || !collector.rows[2].Repair || collector.rows[1].Result.Session != collector.rows[3].Result.Session || collector.rows[2].Result.Session == collector.rows[1].Result.Session {
		t.Fatal("repair identity or original continuation changed")
	}
	if got := collector.rows[0].Summary; got.InputTokens == nil || *got.InputTokens != 33 || got.OutputTokens == nil || *got.OutputTokens != 9 || got.Invocations != 3 {
		t.Fatal("actual report replaced by per-turn totals", got)
	}
	// Zero-charge admission bookkeeping must remain unknown, never fabricated zero usage.
	document, err := projectNativeDocument([]byte(`{"counter_scope":"invocation","managed_sdk_attempt":{"invocation_id":"unknown","generation":1,"state":"active"},"prompt":"SECRET_PROMPT"}`), "usage-observation")
	if err != nil || document.InputTokens != nil || document.OutputTokens != nil || document.CostUSD != nil || document.Complete {
		t.Fatal("unknown attempt inflated", document, err)
	}
	row := nativeEvidenceRow{SourceID: "unknown", Document: document}
	if err = validateNativeEvidence([]nativeEvidenceRow{row}); err != nil {
		t.Fatal(err)
	}
}
func evidenceInt(value int64) *int64 { return &value }
func TestManagedNativeEvidenceForeignReorderedAndRepeatedRows(t *testing.T) {
	raw := []byte(`{"managed_codex_witness":{"response_id":"response","session_id":"thread","turn_id":"turn","witness_sha256":"` + strings.Repeat("a", 64) + `"},"managed_codex_batch":{"threadId":"thread","turnId":"turn","responseId":"response","invocationId":"original","batchId":"batch","permitEpoch":"SECRET_AUTHORITY"},"input_tokens":11,"output_tokens":3}`)
	document, err := projectNativeDocument(raw, "usage-observation")
	if err != nil {
		t.Fatal(err)
	}
	api := nativeEvidenceAPI{Ordinal: 1, Responses: []string{"response"}, Completed: true}
	original := nativeEvidenceRow{Kind: "usage-observation", Phase: "joined", SourceID: "original", Generation: 1, Key: "response", Document: document}
	// Concurrent completion order is not API request order. Independent IDs join both orders.
	rows := []nativeEvidenceRow{original, {API: &api}, evidenceAdmission(t)}
	if err = validateNativeEvidence(rows); err != nil {
		t.Fatal("reordered rows lost identity join", err)
	}
	for _, mode := range []string{"foreign-invocation", "foreign-turn", "foreign-response", "missing-api", "missing-admission", "foreign-admission", "foreign-call", "duplicate-checkpoint", "repeated-api"} {
		t.Run(mode, func(t *testing.T) {
			copyDoc, e := projectNativeDocument(raw, "usage-observation")
			if e != nil {
				t.Fatal(e)
			}
			bad := append([]nativeEvidenceRow(nil), rows...)
			bad[0].Document = copyDoc
			switch mode {
			case "foreign-invocation":
				copyDoc.Batch.Invocation = "other"
			case "foreign-turn":
				copyDoc.Batch.Turn = "other"
			case "foreign-response":
				copyDoc.Witness.Response, copyDoc.Batch.Response = "foreign", "foreign"
			case "missing-api":
				bad = []nativeEvidenceRow{bad[0], bad[2]}
			case "missing-admission":
				bad = bad[:2]
			case "foreign-admission":
				bad[2] = evidenceAdmission(t)
				bad[2].Document.Admission.Invocation = "foreign"
			case "foreign-call":
				copyDoc.Batch.Calls = []string{"foreign"}
			case "duplicate-checkpoint":
				bad = append(bad, bad[0])
			case "repeated-api":
				copyAPI := api
				copyAPI.Ordinal = 2
				bad = append(bad, nativeEvidenceRow{API: &copyAPI})
			}
			e = validateNativeEvidence(bad)
			if e == nil {
				t.Fatal("foreign/duplicate evidence accepted")
			}
			if (mode == "missing-api" || mode == "foreign-response") && e.Error() != "native witness missing actual thread/turn/API response join" {
				t.Fatal("actual API membership control rejected for another reason", e)
			}
		})
	}
	for _, mode := range []string{"source", "batch", "admission-source", "admission-invocation", "coherent"} {
		t.Run("missing-invocation-"+mode, func(t *testing.T) {
			copyDoc, e := projectNativeDocument(raw, "usage-observation")
			if e != nil {
				t.Fatal(e)
			}
			bad := append([]nativeEvidenceRow(nil), rows...)
			bad[0].Document, bad[2] = copyDoc, evidenceAdmission(t)
			want := "engine evidence missing actual invocation identity"
			switch mode {
			case "source":
				bad[0].SourceID = ""
			case "batch":
				copyDoc.Batch.Invocation = ""
				want = "foreign or missing native batch identity"
			case "admission-source":
				bad[2].SourceID = ""
			case "admission-invocation":
				bad[2].Document.Admission.Invocation = ""
				want = "foreign native admission witness"
			case "coherent":
				bad[0].SourceID, copyDoc.Batch.Invocation = "", ""
				bad[2].SourceID, bad[2].Document.Admission.Invocation = "", ""
			}
			if e = validateNativeEvidence(bad); e == nil || e.Error() != want {
				t.Fatal("missing invocation identity lacked its own rejection", e)
			}
		})
	}
	for _, mode := range []string{"valid", "source", "invocation", "coherent"} {
		t.Run("sdk-invocation-"+mode, func(t *testing.T) {
			sdk, e := projectNativeDocument([]byte(`{"managed_sdk_attempt":{"invocation_id":"original","generation":1,"state":"active"}}`), "usage-observation")
			if e != nil {
				t.Fatal(e)
			}
			row := nativeEvidenceRow{SourceID: "original", Document: sdk}
			want := "engine evidence missing actual invocation identity"
			switch mode {
			case "source":
				row.SourceID = ""
			case "invocation":
				sdk.SDK.Invocation = ""
				want = "SDK engine terminal identity missing or foreign"
			case "coherent":
				row.SourceID, sdk.SDK.Invocation = "", ""
			}
			if e = validateNativeEvidence([]nativeEvidenceRow{row}); mode == "valid" {
				if e != nil {
					t.Fatal("valid SDK invocation identity rejected", e)
				}
			} else if e == nil || e.Error() != want {
				t.Fatal("missing SDK invocation identity lacked its own rejection", e)
			}
		})
	}
	for _, mode := range []string{"invocation", "generation", "missing-generation", "thread", "turn", "valid"} {
		for _, order := range []string{"first", "last"} {
			t.Run("repeated-admission-"+mode+"-"+order, func(t *testing.T) {
				first, last := evidenceAdmission(t), evidenceAdmission(t)
				first.Kind, last.Kind = "usage-observation", "usage-observation"
				first.Key, last.Key = "codex-managed-admission", "codex-managed-admission"
				first.Phase, last.Phase = "joined", "later-checkpoint"
				for _, checkpoint := range []nativeEvidenceRow{first, last} {
					checkpoint.Document.Admission.Session = document.Witness.Session
					checkpoint.Document.Admission.Turn = document.Witness.Turn
				}
				changed := first.Document.Admission
				if order == "last" {
					changed = last.Document.Admission
				}
				switch mode {
				case "invocation":
					changed.Invocation = "foreign"
				case "generation":
					changed.Generation = 2
				case "missing-generation":
					changed.Generation = 0
				case "thread":
					changed.Session = "foreign"
				case "turn":
					changed.Turn = "foreign"
				case "valid":
					changed.Session, changed.Turn = "", ""
				}
				checkpoints := []nativeEvidenceRow{first, rows[0], rows[1], last}
				if e := validateNativeEvidence(checkpoints); mode == "valid" {
					if e != nil {
						t.Fatal("valid repeated admissions rejected", e)
					}
				} else if e == nil {
					t.Fatal("foreign admission checkpoint masked by valid checkpoint")
				}
			})
		}
	}
	again := original
	again.Phase = "later-checkpoint"
	rows = append(rows, again)
	if err = validateNativeEvidence(rows); err != nil {
		t.Fatal("same durable charge at a later checkpoint rejected", err)
	}
	var out bytes.Buffer
	if err = writeNativeEvidence(&out, rows); err != nil || strings.Contains(out.String(), "SECRET_AUTHORITY") {
		t.Fatal("authority leaked", err)
	}
}
func TestManagedNativeEvidenceReceiptsAndConversationWhitelist(t *testing.T) {
	raw := []byte(`{"invocation_id":"original","call_id":"call","argument_fingerprint":"fingerprint","result":{"text":"SECRET_REPLY"},"audit_arguments":{"prompt":"SECRET_ARGUMENT"},"token":"SECRET_TOKEN"}`)
	receipt, err := projectNativeDocument(raw, "receipt")
	if err != nil || receipt.Call != "call" || len(receipt.ReplySHA) != 64 {
		t.Fatal(receipt, err)
	}
	state := &workflows.ConversationState{Active: &workflows.ConversationDelivery{ID: "delivery", From: "builder", To: "reviewer", Message: "SECRET_MESSAGE"}, Sessions: map[string]string{"builder": "actual"}, Calls: 1, Turns: 1, MaxCalls: 3, Receipts: map[string]workflows.ConversationReceipt{"call": {Fingerprint: "fingerprint", Reply: json.RawMessage(`"SECRET_REPLY"`)}}, Prompt: "SECRET_PROMPT", Result: "SECRET_RESULT"}
	runtimeRecord, err := projectNativeDocument([]byte(`{"logical_invocation_id":"original","container":{"id":"container","name":"owned","labels":{"fixture":"SECRET_LABEL"}}}`), "runtime")
	if err != nil || runtimeRecord.Container == nil || len(runtimeRecord.Container.LabelsSHA) != 64 {
		t.Fatal("runtime label digest absent", err)
	}
	collector := &managedNativeEvidence{t: t}
	collector.conversation(state)
	var out bytes.Buffer
	if err = writeNativeEvidence(&out, append(collector.rows, nativeEvidenceRow{Document: receipt}, nativeEvidenceRow{Document: runtimeRecord})); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SECRET_REPLY", "SECRET_ARGUMENT", "SECRET_TOKEN", "SECRET_PROMPT", "SECRET_RESULT", "SECRET_MESSAGE", "SECRET_LABEL"} {
		if strings.Contains(out.String(), secret) {
			t.Fatal("unwhitelisted payload escaped")
		}
	}
	if len(collector.rows[0].Conversation.Deliveries) != 1 || collector.rows[0].Conversation.Deliveries[0].ID != "delivery" || collector.rows[0].Conversation.Sessions[0].Session != "actual" || len(collector.rows[0].Conversation.Receipts[0].ReplySHA) != 64 {
		t.Fatal("actual conversation identity/receipt missing")
	}
}
func TestManagedNativeEvidenceBoundsAndTruncation(t *testing.T) {
	for _, mode := range []string{"row", "count", "bytes", "closed"} {
		t.Run(mode, func(t *testing.T) {
			collector := &managedNativeEvidence{t: t}
			row := nativeEvidenceRow{}
			switch mode {
			case "row":
				row.SourceID = strings.Repeat("x", 17<<10)
			case "count":
				collector.rows = make([]nativeEvidenceRow, nativeEvidenceRows)
			case "bytes":
				collector.bytes = nativeEvidenceBytes
			case "closed":
				collector.closed = true
			}
			if collector.add(row) == nil {
				t.Fatal("capture bound accepted")
			}
		})
	}
	for _, raw := range []string{"null", "{", "[]"} {
		if _, err := projectNativeDocument([]byte(raw), "message"); err == nil {
			t.Fatal("truncated/nonobject record accepted")
		}
	}
}

// Assertion failures must retain both goroutines until their actual completion.
// There is deliberately no join timeout; the outer test deadline is fail-stop.
func managedNativeEvidenceJoinFixture(releaseHandler, releaseWorker, startWorker, closeGateway func(), requestDone, finished <-chan struct{}) {
	releaseHandler()
	releaseWorker()
	startWorker()
	<-requestDone
	<-finished
	closeGateway()
}
func managedNativeEvidenceWait(t *testing.T, done <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(message)
	}
}
func TestManagedNativeEvidenceGatewayJoinBeforeCaptureAndClose(t *testing.T) {
	for _, shape := range []string{"ordinary", "hijacked"} {
		t.Run(shape, func(t *testing.T) {
			root := t.TempDir()
			store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			collector := newManagedNativeEvidence(t, root)
			defer collector.joinHandlers()
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce, workerOnce, startOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			gateway := httptest.NewServer(collector.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var output io.Writer = w
				if shape == "hijacked" {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						collector.fail(err)
						return
					}
					defer conn.Close()
					fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n")
					output = conn
				}
				close(entered)
				<-release
				collector.fail(os.WriteFile(filepath.Join(root, "joined.jsonl"), []byte(`{"payload":{"thread_id":"joined-thread"}}`), 0600))
				fmt.Fprint(output, `{"input_tokens":16}`)
			})))
			requestDone := make(chan struct{})
			finished, workerDone, overdue, captureStarted, gatewayClosed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseWorker := func() { workerOnce.Do(func() { close(workerDone) }) }
			startWorker := func() {
				startOnce.Do(func() {
					go func() {
						defer close(finished)
						_ = managedFixtureJoin(workerDone, time.Nanosecond, func(error) { close(overdue) })
						collector.finish(func() { close(captureStarted); gateway.Close(); close(gatewayClosed) })
					}()
				})
			}
			// Register before either goroutine or assertion. A pre-start assertion exit
			// still starts and actually joins the same capture worker after releasing it.
			defer managedNativeEvidenceJoinFixture(unblock, releaseWorker, startWorker, gateway.Close, requestDone, finished)
			go func() {
				defer close(requestDone)
				response, e := (&http.Client{Timeout: 5 * time.Second}).Get(gateway.URL + "/count_tokens")
				if e != nil {
					collector.fail(e)
					return
				}
				_, e = io.Copy(io.Discard, response.Body)
				collector.fail(errors.Join(e, response.Body.Close()))
			}()
			select {
			case <-entered:
			case <-requestDone:
				t.Fatal("fake request ended before handler entry")
			case <-time.After(5 * time.Second):
				t.Fatal("fake handler did not start")
			}
			startWorker()
			managedNativeEvidenceWait(t, overdue, "real join diagnostic did not fire")
			select {
			case <-captureStarted:
				t.Fatal("capture preceded actual Serve done")
			default:
			}
			releaseWorker()
			managedNativeEvidenceWait(t, captureStarted, "capture did not follow actual Serve join")
			if shape == "hijacked" {
				managedNativeEvidenceWait(t, gatewayClosed, "server close did not return with the hijacked handler held")
			}
			select {
			case <-finished:
				unblock()
				t.Fatal("capture returned while handler owned store/gateway")
			case <-time.After(time.Millisecond):
			}
			collector.mu.Lock()
			premature := collector.closed || len(collector.rows) != 0 || collector.err != nil
			collector.mu.Unlock()
			if premature {
				t.Fatal("final capture preceded actual held handler completion")
			}
			unblock()
			<-requestDone
			managedNativeEvidenceWait(t, finished, "actual handler join not observed")
			history := false
			for _, row := range collector.rows {
				if row.Kind == "native-history" && row.Phase == "joined-final" && row.Native.Thread == "joined-thread" {
					history = true
				}
			}
			if collector.err != nil || !collector.closed || !history {
				t.Fatal("capture failed after actual handler join", collector.err)
			}
			// A sequential second finish is idempotent after the first capture closes.
			collector.finish(gateway.Close)
		})
	}
}
func TestManagedNativeEvidenceSDKEngineTerminalJoin(t *testing.T) {
	raw := []byte(`{"managed_sdk_attempt":{"invocation_id":"original","generation":1,"last_generation":2,"session_id":"actual-session","state":"settled","terminal_sha256":"` + strings.Repeat("b", 64) + `","terminal":{"session_id":"actual-session","status":"succeeded","outputs":{"usage":{"input_tokens":16,"output_tokens":5},"text":"SECRET_OUTPUT"}}},"owner":"SECRET_OWNER"}`)
	project := func() *nativeEvidenceDocument {
		document, err := projectNativeDocument(raw, "usage-observation")
		if err != nil {
			t.Fatal(err)
		}
		return document
	}
	api := nativeEvidenceAPI{Ordinal: 1, Responses: []string{"actual-response"}, Completed: true}
	rows := []nativeEvidenceRow{{API: &api}, {SourceID: "original", Document: project()}, {SourceID: "original", Key: "sdk-response:actual-response", Document: &nativeEvidenceDocument{}}}
	if err := validateNativeEvidence(rows); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"foreign-invocation", "foreign-session", "missing-generation", "missing-terminal-sha", "missing-api"} {
		t.Run(mode, func(t *testing.T) {
			bad := append([]nativeEvidenceRow(nil), rows...)
			bad[1].Document = project()
			attempt := bad[1].Document.SDK
			switch mode {
			case "foreign-invocation":
				attempt.Invocation = "foreign"
			case "foreign-session":
				attempt.Session = "foreign"
			case "missing-generation":
				attempt.Generation = 0
			case "missing-terminal-sha":
				attempt.TerminalSHA = ""
			case "missing-api":
				bad = bad[1:]
			}
			if validateNativeEvidence(bad) == nil {
				t.Fatal("broken SDK engine/API correlation accepted")
			}
		})
	}
	var out bytes.Buffer
	if err := writeNativeEvidence(&out, rows); err != nil || strings.Contains(out.String(), "SECRET_") {
		t.Fatal("SDK payload leaked", err)
	}
}

func evidenceAdmission(t *testing.T) nativeEvidenceRow {
	t.Helper()
	document, err := projectNativeDocument([]byte(`{"managed_codex_admission":{"invocation_id":"original","session_id":"actual-thread","turn_id":"actual-turn","original_generation":1,"state":"active"}}`), "usage-observation")
	if err != nil {
		t.Fatal(err)
	}
	// Each control uses its own actual fixture witness identity below.
	document.Admission.Session = ""
	document.Admission.Turn = ""
	return nativeEvidenceRow{SourceID: "original", Document: document}
}
func TestManagedNativeEvidenceAssertionExitJoinsBoth(t *testing.T) {
	closed := func(done <-chan struct{}) bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	for _, started := range []bool{false, true} {
		for first, order := range []string{"request-first", "capture-first"} {
			t.Run(fmt.Sprintf("%s/%s", map[bool]string{false: "before-worker-start", true: "after-worker-start"}[started], order), func(t *testing.T) {
				handlerRelease, workerRelease := make(chan struct{}), make(chan struct{})
				requestFinish, captureFinish := make(chan struct{}), make(chan struct{})
				requestDone, finished := make(chan struct{}), make(chan struct{})
				requestReleased, captureReleased := make(chan struct{}), make(chan struct{})
				requestWitness, captureWitness := make(chan struct{}), make(chan struct{})
				requestWitnessDone, captureWitnessDone := make(chan struct{}), make(chan struct{})
				abort, cleanupDone, storeClosed := make(chan struct{}), make(chan struct{}), make(chan struct{})
				recovered, closeOrder := make(chan any, 1), make(chan bool, 1)
				var handlerOnce, workerOnce, requestOnce, captureOnce, startOnce sync.Once
				releaseHandler := func() { handlerOnce.Do(func() { close(handlerRelease) }) }
				releaseWorker := func() { workerOnce.Do(func() { close(workerRelease) }) }
				finishRequest := func() { requestOnce.Do(func() { close(requestFinish) }) }
				finishCapture := func() { captureOnce.Do(func() { close(captureFinish) }) }
				// Only fallback closes abort; before it, sender exit proves an unbuffered receive.
				runOwner := func(release, released, finish, done, witness, exited chan struct{}) {
					defer func() { close(witness); close(exited) }()
					<-release
					close(released)
					<-finish
					close(done)
					select {
					case witness <- struct{}{}:
					case <-abort:
					}
				}
				startWorker := func() {
					startOnce.Do(func() {
						go runOwner(workerRelease, captureReleased, captureFinish, finished, captureWitness, captureWitnessDone)
					})
				}
				// Independent fallback releases every gate and joins both instrumented owners and caller.
				defer func() {
					for _, release := range []func(){releaseHandler, releaseWorker, finishRequest, finishCapture, startWorker} {
						release()
					}
					close(abort)
					<-requestWitnessDone
					<-captureWitnessDone
					<-cleanupDone
				}()
				go runOwner(handlerRelease, requestReleased, requestFinish, requestDone, requestWitness, requestWitnessDone)
				if started {
					startWorker()
				}
				failure := errors.New("owned injected assertion exit")
				go func() {
					defer func() { close(storeClosed); recovered <- recover(); close(cleanupDone) }()
					defer managedNativeEvidenceJoinFixture(releaseHandler, releaseWorker, startWorker, func() {
						closeOrder <- closed(requestDone) && closed(finished)
					}, requestWitness, captureWitness)
					panic(failure) // Same unwind as Goexit; recover checks the original exit.
				}()
				managedNativeEvidenceWait(t, requestReleased, "owned assertion-exit control overdue")
				managedNativeEvidenceWait(t, captureReleased, "owned assertion-exit control overdue")
				if closed(storeClosed) {
					t.Fatal("cleanup returned before either actual completion")
				}
				finish := []func(){finishRequest, finishCapture}
				finish[first]()
				managedNativeEvidenceWait(t, []chan struct{}{requestDone, finished}[first], "owned assertion-exit control overdue")
				finish[1-first]()
				managedNativeEvidenceWait(t, cleanupDone, "owned assertion-exit control overdue")
				managedNativeEvidenceWait(t, requestWitnessDone, "request join witness was not consumed")
				managedNativeEvidenceWait(t, captureWitnessDone, "capture join witness was not consumed")
				if got, err := <-recovered, nativeEvidenceCloseOrder(closeOrder, 5*time.Second); got != failure || err != nil {
					t.Fatal("original assertion exit or actual join order lost", got, err)
				}
				managedNativeEvidenceWait(t, storeClosed, "store cleanup did not follow joined failure unwind")
			})
		}
	}
}
func TestManagedNativeEvidenceHTTPStatusAndRepeatedFailure(t *testing.T) {
	for _, mode := range []string{"empty", "final", "informational-empty", "informational-final", "informational-write", "informational-flush", "switching", "hijack"} {
		t.Run(mode, func(t *testing.T) {
			collector := &managedNativeEvidence{t: t}
			collector.handlers = sync.NewCond(&collector.mu)
			gateway := httptest.NewServer(collector.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "final":
					w.WriteHeader(201)
				case "informational-empty", "informational-final", "informational-write", "informational-flush":
					w.WriteHeader(103)
					if mode == "informational-final" {
						w.WriteHeader(202)
					} else if mode == "informational-write" {
						fmt.Fprint(w, "body")
					} else if mode == "informational-flush" {
						w.(http.Flusher).Flush()
					}
				case "switching":
					w.WriteHeader(101)
				case "hijack":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						collector.fail(err)
						return
					}
					defer conn.Close()
					fmt.Fprint(conn, "HTTP/1.1 204 No Content\r\n\r\n")
				}
			})))
			join := func() {
				gateway.Close()
				collector.joinHandlers()
			}
			defer join()
			response, err := (&http.Client{Timeout: 5 * time.Second}).Get(gateway.URL)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			join()
			want := map[string]int{"empty": 200, "final": 201, "informational-empty": 200, "informational-final": 202, "informational-write": 200, "informational-flush": 200, "switching": 101, "hijack": 0}[mode]
			wireWant := want
			if mode == "hijack" {
				wireWant = 204
			}
			if collector.err != nil || len(collector.rows) != 1 || collector.rows[0].API.Status != want || collector.rows[0].API.Disconnected != (mode == "hijack") || response.StatusCode != wireWant {
				t.Fatal("observed final status differs from actual HTTP semantics", response.StatusCode, collector.rows, collector.err)
			}
		})
	}
	t.Run("repeated-overflow", func(t *testing.T) {
		collector := &managedNativeEvidence{t: t, rows: make([]nativeEvidenceRow, nativeEvidenceRows)}
		collector.handlers = sync.NewCond(&collector.mu)
		handler := collector.handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		for i := 0; i < 40; i++ {
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/auxiliary", nil))
			collector.usageAt("overflow", "run", workflows.UsageReport{})
			collector.conversation(&workflows.ConversationState{})
			collector.fail(collector.add(nativeEvidenceRow{Kind: "observed-coverage"}))
		}
		collector.fail(errors.New("later distinct failure"))
		if collector.err == nil || collector.err.Error() != "native evidence serialization or bound failure" || len(collector.rows) != nativeEvidenceRows || collector.active != 0 || collector.ordinal != 40 {
			t.Fatal("repeated failure amplified diagnosis or retained rows", collector.err)
		}
	})
}
func TestManagedNativeEvidenceHistoryReaders(t *testing.T) {
	for _, mode := range []string{"valid", "malformed", "truncated", "token", "file", "aggregate"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			raw := []byte(`{"type":"event","payload":{"thread_id":"thread","turn_id":"turn","call_id":"call","response_id":"response","usage":{"input_tokens":7},"text":"SECRET_HISTORY"}}`)
			content := append(append([]byte(nil), raw...), '\n')
			switch mode {
			case "malformed":
				content = []byte("{]\n")
			case "truncated":
				content = []byte(`{"payload":`)
			case "token":
				content = []byte(strings.Repeat(" ", 4<<20) + "{}\n")
			}
			file := filepath.Join(root, "a.jsonl")
			if err := os.WriteFile(file, content, 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "file" {
				if err := os.Truncate(file, (64<<20)+1); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "aggregate" {
				// Small valid lines with bounded padding; the second file is sparse.
				chunk := []byte(strings.Repeat(" ", (1<<20)-3) + "{}\n")
				f, err := os.Create(file)
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 33; i++ {
					_, err = f.Write(chunk)
					if err != nil {
						break
					}
				}
				if err = errors.Join(err, f.Close(), os.WriteFile(filepath.Join(root, "b.jsonl"), nil, 0600), os.Truncate(filepath.Join(root, "b.jsonl"), 33<<20)); err != nil {
					t.Fatal(err)
				}
			}
			collector := &managedNativeEvidence{t: t, root: root}
			err := collector.nativeHistory("reader")
			if mode != "valid" {
				want := map[string]string{"malformed": "native history projection truncated", "truncated": "native history projection truncated", "token": "bufio.Scanner: token too long", "file": "native history missing or exceeds bound", "aggregate": "aggregate native history exceeded bound"}[mode]
				if err == nil || err.Error() != want {
					t.Fatal("reader bound/truncation not isolated", err)
				}
				return
			}
			lineSHA, fileSHA := sha256.Sum256(raw), sha256.Sum256(content)
			if err != nil || len(collector.rows) != 2 {
				t.Fatal("history reader lost records", collector.rows, err)
			}
			row, tail := collector.rows[0], collector.rows[1]
			if row.SourceID != "a.jsonl" || row.Phase != "reader" || row.Key != "event" || row.Line != 1 || row.SHA != fmt.Sprintf("%x", lineSHA) || row.Native.Thread != "thread" || row.Native.Turn != "turn" || row.Native.Call != "call" || row.Native.Response != "response" || row.Native.Usage.Input == nil || *row.Native.Usage.Input != 7 || tail.Kind != "native-history-file" || tail.SHA != fmt.Sprintf("%x", fileSHA) || tail.Line != 1 {
				t.Fatal("history identities or original-byte hashes changed", collector.rows)
			}
			var output bytes.Buffer
			if err = writeNativeEvidence(&output, collector.rows); err != nil || strings.Contains(output.String(), "SECRET_HISTORY") {
				t.Fatal("history whitelist failed", err)
			}
		})
	}
}
func TestManagedNativeEvidencePopulatedReadonlySnapshot(t *testing.T) {
	root := t.TempDir()
	store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "state", "state.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	raw := []byte(`{"id":"record","invocation_id":"inv","origin_run_id":"run","run_id":"run","worker_id":"worker","request_id":"request","status":"active","input_tokens":7,"session_id":"session","call_id":"call","logical_invocation_id":"inv","result":{"session_id":"session","status":"succeeded"},"container":{"id":"container","labels":{"secret":"SECRET_SQL"}},"prompt":"SECRET_SQL"}`)
	attemptRaw := []byte(strings.TrimSuffix(string(raw), "}") + `,"conversation":{"calls":1,"sessions":{"builder":"session"},"prompt":"SECRET_SQL"}}`)
	// Use the actual migrated schema, including foreign keys and indexed columns.
	if _, err = db.Exec("PRAGMA foreign_keys=ON; INSERT INTO runs(id,status,record,snapshot,updated) VALUES('run','active','{}','{}','')"); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"INSERT INTO usage_invocations(id,origin_id,record) VALUES('inv','run',?)",
		"INSERT INTO usage_observations VALUES('inv','observation',?)",
		"INSERT INTO workers VALUES('worker','run','','builder','active',?)",
		"INSERT INTO messages VALUES('message','worker','request',1,'active',?)",
		"INSERT INTO attempts VALUES('attempt','run','job','step',0,1,'active',?)",
		"INSERT INTO invocations VALUES('inv','run',1,'active',?,0)",
		"INSERT INTO tool_calls VALUES('run',1,'inv','call','engine','lookup','fingerprint','done',?)",
		"INSERT INTO usage_session_counters VALUES('run','scope',?)",
	} {
		payload := raw
		if strings.HasPrefix(query, "INSERT INTO attempts ") {
			payload = attemptRaw
		}
		if _, err = db.Exec(query, payload); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	collector := &managedNativeEvidence{t: t, root: root}
	if err = collector.snapshot("populated"); err != nil || len(collector.rows) != 9 || collector.rows[8].Kind != "store-checkpoint" || len(collector.rows[8].Tables) != 8 {
		t.Fatal("populated snapshot incomplete", collector.rows, err)
	}
	sum, reply, labels := sha256.Sum256(raw), sha256.Sum256([]byte(`{"session_id":"session","status":"succeeded"}`)), sha256.Sum256([]byte(`{"secret":"SECRET_SQL"}`))
	attemptSum := sha256.Sum256(attemptRaw)
	expectedHashes := [8][32]byte{sum, sum, sum, attemptSum, sum, sum, sum, sum}
	ids := []string{"inv", "inv", "message", "attempt", "worker", "inv", "inv", "run"}
	keys := []string{"", "observation", "", "", "", "", "call", "scope"}
	for i, row := range collector.rows[:8] {
		d := row.Document
		if row.SourceID != ids[i] || row.Key != keys[i] || row.Phase != "populated" || row.SHA != fmt.Sprintf("%x", expectedHashes[i]) || d == nil || collector.rows[8].Tables[i].Kind != row.Kind || collector.rows[8].Tables[i].Rows != 1 {
			t.Fatal("SQL source identity, digest or table count lost", row)
		}
		valid := []bool{
			d.UsageIdentity.ID == "inv",
			d.InputTokens != nil && *d.InputTokens == 7,
			d.Worker == "worker" && d.Request == "request",
			d.Conversation != nil && d.Conversation.Calls == 1 && len(d.Conversation.Sessions) == 1 && d.Conversation.Sessions[0].Session == "session",
			d.ID == "record" && d.Status == "active",
			d.Logical == "inv" && d.Container != nil && d.Container.ID == "container" && d.Container.LabelsSHA == fmt.Sprintf("%x", labels),
			d.Call == "call" && d.ReplySHA == fmt.Sprintf("%x", reply),
			d.Counter != nil && d.Counter.Session == "session" && d.Counter.InputTokens != nil && *d.Counter.InputTokens == 7,
		}
		if !valid[i] {
			t.Fatal("populated typed projection lost", row.Kind, d)
		}
	}
	var output bytes.Buffer
	after, readErr := os.ReadFile(file)
	final, statErr := os.Stat(file)
	if err = writeNativeEvidence(&output, collector.rows); err != nil || strings.Contains(output.String(), "SECRET_SQL") || readErr != nil || statErr != nil || !bytes.Equal(before, after) || info.Mode() != final.Mode() || !info.ModTime().Equal(final.ModTime()) {
		t.Fatal("readonly SQL preservation or whitelist failed", err, readErr, statErr)
	}
}

// Diagnostic only: the fixture's independent fallback still joins actual owners.
func nativeEvidenceCloseOrder(order <-chan bool, budget time.Duration) error {
	select {
	case joined := <-order:
		if !joined {
			return errors.New("gateway close preceded actual request/capture joins")
		}
		return nil
	case <-time.After(budget):
		return errors.New("gateway close callback missing after cleanup completed")
	}
}
func TestManagedNativeEvidenceMissingCloseDiagnostic(t *testing.T) {
	for _, mode := range []string{"joined", "unjoined", "missing"} {
		t.Run(mode, func(t *testing.T) {
			order := make(chan bool, 1)
			if mode != "missing" {
				order <- mode == "joined"
			}
			budget := map[string]time.Duration{"joined": 5 * time.Second, "unjoined": 5 * time.Second, "missing": time.Millisecond}[mode]
			want := map[string]string{"joined": "", "unjoined": "gateway close preceded actual request/capture joins", "missing": "gateway close callback missing after cleanup completed"}[mode]
			if err := nativeEvidenceCloseOrder(order, budget); (err == nil) != (want == "") || err != nil && err.Error() != want {
				t.Fatal("missing or premature callback diagnostic lost", err)
			}
		})
	}
}
