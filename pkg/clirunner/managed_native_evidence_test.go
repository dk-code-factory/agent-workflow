package clirunner

// Test-only projections: the production protocol, authority and raw fixture rows
// are unchanged. Only typed projections are emitted; raw bytes never become artifact fields.
import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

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

func nativeEvidenceHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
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

func validateNativeEvidence(rows []nativeEvidenceRow) error {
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
