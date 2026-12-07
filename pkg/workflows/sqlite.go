package workflows

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	_ "modernc.org/sqlite"
)

const RunStatusNeedsAttention = "needs_attention"

// reusableInvocation is installed only by the reusable workflow executor.
type reusableInvocation struct {
	ParentRunID string `json:"parent_run_id"`
	JobID       string `json:"job_id"`
	Iteration   int    `json:"iteration"`
}

// Snapshot is the admitted definition closure and nonsecret execution context.
// Credentials are resolved again on resume; values never belong here.
type Snapshot struct {
	CallerDeadline     *CallerDeadline           `json:"caller_deadline,omitempty"`
	NativePlan         *NativePlanBinding        `json:"native_plan,omitempty"`
	ReusableInvocation *reusableInvocation       `json:"reusable_invocation,omitempty"`
	SkillInputs        map[string]string         `json:"skill_inputs,omitempty"`
	Package            *PackageBinding           `json:"package,omitempty"`
	CredentialAliases  map[string]string         `json:"credential_aliases,omitempty"`
	ActionContracts    map[string]ActionContract `json:"application_actions,omitempty"`
	Execution          runtimeexec.Policy        `json:"execution,omitempty"`
	Metadata           map[string]any            `json:"metadata,omitempty"`
	Version            int                       `json:"version"`
	Definitions        map[string]*Workflow      `json:"definitions"`
	Hashes             map[string]string         `json:"hashes"`
	Inputs             map[string]any            `json:"inputs,omitempty"`
	Event              map[string]any            `json:"event,omitempty"`
	SecretRefs         map[string]string         `json:"secret_refs,omitempty"`
	RequestID          string                    `json:"request_id,omitempty"`
	RequiredSecrets    []string                  `json:"required_secrets,omitempty"`
	Roles              json.RawMessage           `json:"roles,omitempty"`
	Parallel           int                       `json:"parallel"`
}

type Attempt struct {
	ChecklistFailure string             `json:"checklist_failure,omitempty"`
	AgentTask        *AgentTaskDispatch `json:"agent_task,omitempty"`
	Conversation     *ConversationState `json:"conversation,omitempty"`
	InputFingerprint string             `json:"input_fingerprint,omitempty"`
	Phase            string             `json:"phase,omitempty"`
	TaskAttemptID    string             `json:"task_attempt_id,omitempty"`
	TaskOutputs      map[string]any     `json:"task_outputs,omitempty"`
	RepairCount      int                `json:"repair_count,omitempty"`
	RepairOutputs    []map[string]any   `json:"repair_outputs,omitempty"`
	ID               string             `json:"id"`
	RunID            string             `json:"run_id"`
	JobID            string             `json:"job_id"`
	StepID           string             `json:"step_id"`
	Iteration        int                `json:"iteration"`
	Number           int                `json:"number"`
	Status           string             `json:"status"`
	StartedAt        time.Time          `json:"started_at"`
	FinishedAt       time.Time          `json:"finished_at,omitempty"`
	Result           StepExecution      `json:"result"`
}

type Event struct {
	Version  int             `json:"version"`
	Sequence int64           `json:"sequence"`
	RunID    string          `json:"run_id"`
	Time     time.Time       `json:"time"`
	Type     string          `json:"type"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// Journal supplements the compatibility checkpoint interface with durable
// admission and completion. Completion is committed before a dependent starts.
type Journal interface {
	RunStore
	Admit(context.Context, *Run, Snapshot) error
	Load(context.Context, string) (*Run, Snapshot, error)
	Begin(context.Context, string, string, string, int, bool) (Attempt, bool, error)
	Complete(context.Context, Attempt, StepExecution) error
	Claim(context.Context, *Run, string) error
	RecordAttempt(context.Context, Attempt) error
}

type SQLiteStore struct {
	nativePlanMu      sync.RWMutex
	nativePlanEngine  NativePlanVerifier
	nativePlanHeaders nativePlanHeaderCache
	nativePlanReads   nativePlanHeaderReadCache
	taskGroupCache    *checkpointTaskGroupCache
	journalSQL        *journalStatementCache
	db                *sql.DB
	Dir               string
}

func OpenSQLite(dir string) (*SQLiteStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// Create privately before SQLite opens it (also protects WAL/SHM via directory).
	path := filepath.Join(dir, "state.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	dsn, err := sqliteDSN(path, false)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &SQLiteStore{db: db, Dir: dir, taskGroupCache: &checkpointTaskGroupCache{}, journalSQL: &journalStatementCache{}}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		_ = db.Close()
		return nil, err
	}
	if version > schemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("unsupported state schema version %d (maximum %d)", version, schemaVersion)
	}
	if _, err = db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Only empty stores are initialized here. Upgrades require an explicit
	// Migrate call under exclusive workspace ownership; inspection never upgrades.
	if version == 0 {
		lock, lockErr := ownership.Own(dir)
		if lockErr != nil {
			_ = db.Close()
			return nil, lockErr
		}
		err = s.Migrate(context.Background(), lock)
		_ = lock.Close()
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return s, nil
}
func (s *SQLiteStore) Close() error { return s.db.Close() }
func newID() string { // crypto/rand is shared with the executor's admission helper.
	return randomID()
}
func snapshotFor(all map[string]*Workflow, req RunRequest, roles json.RawMessage, parallel int) (Snapshot, error) {
	if req.Package != nil && req.packageBinding != nil && req.packageBinding.Dispatch != nil && req.RequestID != req.packageBinding.Dispatch.AdmissionRequestID() {
		return Snapshot{}, fmt.Errorf("dispatcher intent differs from admission request ID")
	}
	s := Snapshot{CallerDeadline: req.callerDeadline, ReusableInvocation: req.reusable, SkillInputs: req.skillInputs, Package: req.packageBinding, CredentialAliases: req.credentialAliases, RequestID: req.RequestID, Metadata: req.Metadata, Version: 1, Definitions: all, Hashes: map[string]string{}, Inputs: req.Inputs, Event: req.Event, SecretRefs: req.SecretRefs, Roles: roles, Parallel: parallel}
	if req.nativePlanBinding != nil {
		s.Version = nativePlanSnapshotVersion
		s.NativePlan = req.nativePlanBinding
	}
	s.Execution = req.Execution
	s.ActionContracts = req.actionContracts
	if s.NativePlan != nil {
		var err error
		s.Hashes, err = nativeSnapshotHashes(all)
		if err != nil {
			return s, err
		}
	} else {
		for k, w := range all {
			b, err := json.Marshal(w)
			if err != nil {
				return s, err
			}
			h := sha256.Sum256(b)
			s.Hashes[k] = hex.EncodeToString(h[:])
		}
	}
	if s.Package != nil && s.Package.Dispatch != nil {
		s.Hashes[DispatchSnapshotHashKey] = actionHash(s.Package)
	}
	for k := range req.Secrets {
		s.RequiredSecrets = append(s.RequiredSecrets, k)
	}
	return s, nil
}
func addEvent(ctx context.Context, tx *sql.Tx, id, kind string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO events(run_id,time,type,data) VALUES(?,?,?,?)", id, time.Now().UTC().Format(time.RFC3339Nano), kind, data)
	return err
}
func (s *SQLiteStore) Admit(ctx context.Context, r *Run, snap Snapshot) error {
	if snap.NativePlan != nil {
		origin := originID(r, snap)
		if r.OriginID != "" && r.OriginID != origin {
			return nativePlanInvalid()
		}
		r.OriginID = origin
		if err := nativePlanMarkers(r, snap); err != nil {
			return err
		}
	}
	if r.Generation == 0 {
		r.Generation = 1
	}
	b, err := marshalRunRecord(r)
	if err != nil {
		return err
	}
	p, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return err
	}
	if err = checkEffectAdmission(ctx, tx, originID(r, snap)); err != nil {
		return err
	}
	if edge := snap.ReusableInvocation; edge != nil {
		if err = checkNativeHandleJobAdmission(ctx, tx, edge.ParentRunID, edge.JobID); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO runs(id,status,record,snapshot,updated,origin_id,generation,owner,admitted) VALUES(?,?,?,?,?,?,?,?,?)", r.ID, r.Status, b, p, time.Now().UTC().Format(time.RFC3339Nano), originID(r, snap), r.Generation, r.Owner, time.Now().UTC().UnixNano()); err != nil {
		return err
	}
	if err = s.linkTaskGroup(ctx, tx, r, snap); err != nil {
		return err
	}
	if err = s.linkHelperAssets(ctx, tx, r, snap); err != nil {
		return err
	}
	if err = s.linkNativePlan(ctx, tx, r, snap); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO executions(run_id,generation,retry_uncertain,admitted,status,record) VALUES(?,?,0,?,?,?)", r.ID, r.Generation, time.Now().UTC().UnixNano(), r.Status, b); err != nil {
		return err
	}
	if snap.RequestID != "" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO admission_requests VALUES(?,?)", snap.RequestID, r.ID); err != nil {
			return err
		}
	}
	if err = addEvent(ctx, tx, r.ID, "run.admitted", map[string]any{"workflow_ref": r.WorkflowRef}); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *SQLiteStore) Save(ctx context.Context, r *Run) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return err
	}
	// Publish final outcomes under the same transaction as input controls. A
	// control acknowledged after the executor's last observation must still win.
	final := *r
	if final.Status != RunStatusRunning && final.Status != RunStatusQueued && final.Status != RunStatusNeedsAttention {
		var origin string
		if err = tx.QueryRowContext(ctx, "SELECT origin_id FROM runs WHERE id=?", r.ID).Scan(&origin); err != nil {
			return err
		}
		control, controlErr := inputControlTx(ctx, tx, origin)
		if controlErr != nil {
			return controlErr
		}
		publicationRunOutcome(final, control, origin == r.ID, time.Now().UTC()).apply(&final)
	}
	if err = saveRunTx(ctx, tx, &final); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	*r = final
	return nil
}

// saveRunTx lets recovery publish its outcome and continuation intent together.
func saveRunTx(ctx context.Context, tx *sql.Tx, r *Run) error {
	owner := r.Owner
	if r.Status != RunStatusRunning && r.Status != RunStatusQueued {
		owner = ""
	}
	stored := *r
	// Bound records compare the retained owner with the SQL execution fence.
	// Preserve the legacy result encoding, which predates that invariant.
	if stored.NativePlanSHA != "" {
		stored.Owner = owner
	}
	b, err := marshalRunRecord(&stored)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE runs SET status=?,record=?,updated=?,owner=? WHERE id=? AND generation=? AND owner=?", r.Status, b, time.Now().UTC().Format(time.RFC3339Nano), owner, r.ID, r.Generation, r.Owner)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("run %s is absent or execution ownership changed", r.ID)
	}
	if _, err = tx.ExecContext(ctx, "UPDATE executions SET status=?,record=? WHERE run_id=? AND generation=?", r.Status, b, r.ID, r.Generation); err != nil {
		return err
	}
	if err = addRunCheckpointEvent(ctx, tx, r); err != nil {
		return err
	}
	r.Owner = owner
	return nil
}
func (s *SQLiteStore) Load(ctx context.Context, id string) (*Run, Snapshot, error) {
	var b, p []byte
	var r Run
	var snap Snapshot
	if err := s.db.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner FROM runs WHERE id=?", id).Scan(&b, &p, &r.Generation, &r.Owner); err != nil {
		return nil, snap, err
	}
	run, snap, err := decodeNativePlanCheckpoint(b, p, r.Generation, r.Owner, true)
	if err != nil {
		return nil, snap, err
	}
	verifier := s.nativePlanVerifier()
	if snap.NativePlan != nil && verifier == nil {
		return nil, snap, ErrNativePlanExecutionDisabled
	}
	if err := s.verifyNativePlan(ctx, id, verifier); err != nil {
		return nil, snap, err
	}
	return run, snap, nil
}

func decodeCheckpoint(b, p []byte, generation int64, owner string) (*Run, Snapshot, error) {
	return decodeNativePlanCheckpoint(b, p, generation, owner, false)
}

func decodeNativePlanCheckpoint(b, p []byte, generation int64, owner string, inspectBound bool) (*Run, Snapshot, error) {
	return decodeNativePlanCheckpointRetained(b, p, generation, owner, inspectBound, nil)
}

func decodeNativePlanCheckpointRetained(b, p []byte, generation int64, owner string, inspectBound bool, retained **nativePlanRetainedCheckpoint) (*Run, Snapshot, error) {
	if retained != nil {
		*retained = nil
	}
	var snap Snapshot
	r := Run{Generation: generation, Owner: owner}
	hasOwner, err := decodeRunRecordWithOwnerMarker(b, &r)
	if err != nil {
		return nil, snap, err
	}
	decoded := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: p}
	var weight nativeSnapshotWeightDebit
	if err := decoded.decode(p); err != nil {
		return nil, snap, err
	}
	// The initial decoder inspected these same owned bytes. Reuse only its
	// marker presence within this call; every fresh checkpoint classifies anew.
	if hasOwner || nativePlanJSONField(b, "native_plan_sha") || nativePlanJSONField(p, "native_plan") || snap.Version == nativePlanSnapshotVersion {
		retained := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(r)}
		if !hasOwner || nativePlanStrictJSON(b, &retained) != nil || (!decoded.strict.matches(p) && nativePlanStrictJSONDepth(p, &snap, 128) != nil) || r.NativePlanSHA == "" || snap.NativePlan == nil {
			return nil, snap, nativePlanInvalid()
		}
		r = Run(retained.nativePlanRunJSON)
		r.Owner = retained.Owner
		canonicalRun, runErr := marshalRunRecord(&r)
		var canonicalSnapshot []byte
		var snapErr error
		var snapshotMatches bool
		if decoded.strict.matches(p) {
			// Hydration just constructed these exact canonical definitions from
			// this read's graph. No caller can mutate it before this check. Keep
			// the complete envelope/definition allowance and JSON byte comparison;
			// only avoid constructing the same canonical definitions twice.
			var wire nativeSnapshotWire
			wire, snapErr = snap.nativeJSONRetainedWire(decoded.strict.canonical, &weight, &decoded.strict.encoding)
			snapshotMatches = wire.equal(p)
		} else {
			canonicalSnapshot, snapErr = json.Marshal(snap)
			snapshotMatches = bytes.Equal(p, canonicalSnapshot)
		}
		if runErr != nil || snapErr != nil || !bytes.Equal(b, canonicalRun) || !snapshotMatches {
			return nil, snap, nativePlanInvalid()
		}
	}
	if snap.NativePlan != nil && (r.Generation != generation || r.Owner != owner || r.OriginID != nativeString(snap.Metadata, "origin_run_id")) {
		return nil, snap, nativePlanInvalid()
	}
	r.OriginID = nativeString(snap.Metadata, "origin_run_id")
	if r.Version > 1 {
		return nil, snap, fmt.Errorf("unsupported result version %d", r.Version)
	}
	if err := nativePlanMarkers(&r, snap); err != nil {
		return nil, snap, err
	}
	if snap.NativePlan != nil && !inspectBound {
		return nil, snap, ErrNativePlanExecutionDisabled
	}
	if snap.Version != 1 && snap.Version != nativePlanSnapshotVersion {
		return nil, snap, fmt.Errorf("unsupported snapshot version %d", snap.Version)
	}
	if retained != nil && snap.NativePlan != nil && decoded.strict.matches(p) {
		*retained = &nativePlanRetainedCheckpoint{run: r, snapshot: snap, canonical: decoded.strict.canonical, weight: weight, encoding: decoded.strict.encoding}
	}
	return &r, snap, nil
}
func (s *SQLiteStore) Begin(ctx context.Context, run, job, step string, iteration int, retry bool) (Attempt, bool, error) {
	return s.BeginInput(ctx, run, job, step, iteration, retry, "", false, "")
}
func (s *SQLiteStore) BeginBlock(ctx context.Context, run, job, step string, iteration int) (Attempt, bool, error) {
	return s.beginInput(ctx, run, job, step, iteration, true, "", true, "", "orchestration")
}
func (s *SQLiteStore) BeginConversation(ctx context.Context, run, job, step string, iteration int, fingerprint, logical string) (Attempt, bool, error) {
	return s.beginInput(ctx, run, job, step, iteration, true, fingerprint, false, logical, "conversation")
}
func (s *SQLiteStore) BeginInput(ctx context.Context, run, job, step string, iteration int, retry bool, fingerprint string, replaySafe bool, logical string) (Attempt, bool, error) {
	return s.beginInput(ctx, run, job, step, iteration, retry, fingerprint, replaySafe, logical, "")
}
func (s *SQLiteStore) beginInput(ctx context.Context, run, job, step string, iteration int, retry bool, fingerprint string, replaySafe bool, logical, phase string) (Attempt, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Attempt{}, false, err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return Attempt{}, false, err
	}
	if err = managedTaskCoordinateHold(ctx, tx, run, job, step, iteration, logical); err != nil {
		return Attempt{}, false, err
	}
	var b []byte
	var last Attempt
	if logical == "" {
		err = tx.QueryRowContext(ctx, "SELECT record FROM attempts WHERE run_id=? AND job_id=? AND step_id=? AND iteration=? ORDER BY number DESC LIMIT 1", run, job, step, iteration).Scan(&b)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT a.record FROM attempts a JOIN runs r ON r.id=a.run_id WHERE json_extract(CAST(r.snapshot AS TEXT),'$.metadata.iteration_logical_run_id')=? AND a.job_id=? AND a.step_id=? AND a.iteration=? ORDER BY a.rowid DESC LIMIT 1`, logical, job, step, iteration).Scan(&b)
	}
	if err == nil {
		if err = decodeJSONWithNumbers(b, &last); err != nil {
			return last, false, err
		}
		if phase == "conversation" && last.InputFingerprint != fingerprint {
			return last, false, fmt.Errorf("%w: conversation input changed for %s/%s", ErrActionIntegrity, job, step)
		}
		if last.Phase == "lifecycle_completed" || last.Phase == "lifecycle_task_completed" {
			if fingerprint != "" && last.InputFingerprint != fingerprint {
				return last, false, fmt.Errorf("%w: lifecycle effect input changed for %s/%s", ErrActionIntegrity, job, step)
			}
			if logical != "" && last.RunID != run && last.Status != RunStatusSucceeded {
				return last, false, fmt.Errorf("%w: incomplete lifecycle item requires application reconciliation before fresh physical replay", ErrActionIntegrity)
			}
		}
		if last.Phase == "lifecycle_completed" {
			return last, true, nil
		}
		if last.Phase == "lifecycle_task_completed" {
			return last, false, nil
		}
		if last.Status == RunStatusSucceeded || last.Status == RunStatusSkipped {
			if fingerprint == "" || last.InputFingerprint == fingerprint {
				return last, true, nil
			}
			if !replaySafe {
				return last, false, fmt.Errorf("%w: completed effect input changed for %s/%s", ErrActionIntegrity, job, step)
			}
		}
		if logical != "" && last.RunID != run && !replaySafe && phase != "conversation" {
			return last, false, fmt.Errorf("%w: incomplete item effect %s/%s requires application reconciliation before fresh physical replay", ErrActionIntegrity, job, step)
		}
		if !retry && !schemaPhase(last.Phase) && last.Status != RunStatusSucceeded && last.Status != RunStatusSkipped {
			return last, false, fmt.Errorf("step %s/%s has %s attempt %s; explicit --retry-uncertain is required", job, step, last.Status, last.ID)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return last, false, err
	}
	if err = checkEffectAdmission(ctx, tx, run); err != nil {
		return Attempt{}, false, err
	}
	a := Attempt{Phase: phase, InputFingerprint: fingerprint, ID: newID(), RunID: run, JobID: job, StepID: step, Iteration: iteration, Number: last.Number + 1, Status: RunStatusRunning, StartedAt: time.Now().UTC()}
	if err = checkNativeHandleJobAdmission(ctx, tx, run, job); err != nil {
		return Attempt{}, false, err
	}
	if (phase == "orchestration" || phase == "conversation") && last.Conversation != nil {
		a.Conversation = last.Conversation
	}
	if schemaPhase(last.Phase) && (fingerprint == "" || last.InputFingerprint == fingerprint) {
		a.Phase = last.Phase
		a.AgentTask = last.AgentTask
		a.TaskAttemptID = last.TaskAttemptID
		a.TaskOutputs = last.TaskOutputs
		a.RepairCount = last.RepairCount
		a.RepairOutputs = last.RepairOutputs
	}
	b, err = json.Marshal(a)
	if err != nil {
		return a, false, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO attempts VALUES(?,?,?,?,?,?,?,?)", a.ID, run, job, step, iteration, a.Number, a.Status, b); err != nil {
		return a, false, err
	}
	if err = addEvent(ctx, tx, run, "step.admitted", a); err != nil {
		return a, false, err
	}
	return a, false, tx.Commit()
}
func (s *SQLiteStore) Complete(ctx context.Context, a Attempt, result StepExecution) error {
	a.Result = result
	a.Status = result.Status
	a.FinishedAt = time.Now().UTC()
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return err
	}
	if err = settleManagedTaskAttempt(ctx, tx, a, result); err != nil {
		return err
	}
	for _, name := range []string{"stdout", "stderr"} {
		if output, ok := result.Outputs[name].(string); ok {
			h := sha256.Sum256([]byte(output))
			artifactID := a.ID + "-" + name
			if _, err = tx.ExecContext(ctx, "INSERT INTO artifacts VALUES(?,?,?,?,?,?)", artifactID, a.RunID, a.ID, name, hex.EncodeToString(h[:]), []byte(output)); err != nil {
				return err
			}
		}
	}
	res, err := tx.ExecContext(ctx, "UPDATE attempts SET status=?,record=? WHERE id=? AND status='running'", a.Status, b, a.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("attempt %s is no longer running", a.ID)
	}
	if err = addEvent(ctx, tx, a.RunID, "step."+a.Status, a); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *SQLiteStore) Attempts(ctx context.Context, id string) ([]Attempt, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT record FROM attempts WHERE run_id IN (SELECT id FROM runs WHERE id=? OR origin_id=?) ORDER BY rowid", id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Attempt{}
	for rows.Next() {
		var b []byte
		var a Attempt
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		if err = decodeJSONWithNumbers(b, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (s *SQLiteStore) List(ctx context.Context) ([]Run, error) {
	return s.listRecords(ctx, "SELECT record,generation,owner FROM runs ORDER BY updated DESC")
}
func (s *SQLiteStore) listRecords(ctx context.Context, query string, args ...any) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var b []byte
		var r Run
		if err = rows.Scan(&b, &r.Generation, &r.Owner); err != nil {
			return nil, err
		}
		if err = decodeRunRecord(b, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *SQLiteStore) Events(ctx context.Context, id string, after int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT sequence,run_id,time,type,data FROM events WHERE run_id IN (SELECT id FROM runs WHERE id=? OR origin_id=?) AND sequence>? ORDER BY sequence LIMIT 1000", id, id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		e := Event{Version: 1, RunID: id}
		var stamp string
		if err = rows.Scan(&e.Sequence, &e.RunID, &stamp, &e.Type, &e.Data); err != nil {
			return nil, err
		}
		e.Version = checkpointEventVersion(e.Type, e.Data)
		e.Time, _ = time.Parse(time.RFC3339Nano, stamp)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Recover is called only while holding exclusive workspace ownership. It never
// replays effects or claims a process is dead based on a reused PID.
func (s *SQLiteStore) Recover(ctx context.Context) error {
	if err := s.verifyAllNativePlans(ctx); err != nil {
		return err
	}
	if err := s.RecoverToolCalls(ctx); err != nil {
		return err
	}
	runs, err := s.listRecords(ctx, "SELECT record,generation,owner FROM runs WHERE status='running'")
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.Status == RunStatusRunning {
			r.Status = RunStatusNeedsAttention
			r.FailureClass = "owner_loss"
			canceled, err := s.CancellationRequested(ctx, r.ID)
			if err != nil {
				return err
			}
			if canceled {
				var pending int
				if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM invocations WHERE run_id=? AND state!='cleaned'", r.ID).Scan(&pending); err != nil {
					return err
				}
				if pending == 0 {
					r.Status = RunStatusCanceled
				}
			}
			r.Error = "execution owner stopped; inspect workspace and attempts before explicit resume"
			if err = s.Save(ctx, &r); err != nil {
				return err
			}
		}
	}
	return s.recoverInputWaits(ctx)
}

// Delete retires one terminal record. Native-plan origins with retained
// descendants require family-aware deletion; legacy origins remain independent.
func (s *SQLiteStore) Delete(ctx context.Context, id string) error {
	if err := s.CheckInvocationCleanup(ctx, id); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var descendants bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM runs WHERE origin_id=? AND id<>?)", id, id).Scan(&descendants); err != nil {
		return err
	}
	if descendants {
		// Classify and delete in one transaction so a concurrent admission cannot
		// attach a native descendant between the guard and retirement. Include
		// retained references when damaged checkpoints have lost their markers.
		native, _, err := s.scanNativePlanFamilyHeaders(ctx, tx, id, nil)
		if err != nil {
			return err
		}
		if !native {
			native, err = s.hasNativePlanReferencesAt(ctx, tx, id)
			if err != nil {
				return err
			}
		}
		if native {
			return fmt.Errorf("native-plan origin has retained descendants")
		}
	}
	res, err := tx.ExecContext(ctx, retentionDeleteRun+" AND NOT EXISTS(SELECT 1 FROM runs origin WHERE origin.id=runs.origin_id AND origin.status IN ('waiting','interrupted'))", id, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("run is absent or still needs recovery")
	}
	return tx.Commit()
}

// Claim atomically transfers a suspended/queued run into execution. A second
// contender cannot launch effects even if it loaded the same prior checkpoint.
func (s *SQLiteStore) Claim(ctx context.Context, r *Run, previous string) error {
	if err := s.verifyNativePlan(ctx, r.ID, s.currentNativePlanVerifier()); err != nil {
		return err
	}
	oldOwner := r.Owner
	r.Owner = newID()
	b, err := marshalRunRecord(r)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkEffectAdmission(ctx, tx, r.ID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE runs SET status=?,record=?,updated=?,owner=? WHERE id=? AND status=? AND generation=? AND owner=?", r.Status, b, time.Now().UTC().Format(time.RFC3339Nano), r.Owner, r.ID, previous, r.Generation, oldOwner)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("run %s was claimed by another execution owner", r.ID)
	}
	if err = addEvent(ctx, tx, r.ID, "run.claimed", map[string]string{"previous_status": previous}); err != nil {
		return err
	}
	return tx.Commit()
}

type Artifact struct {
	ID        string `json:"id"`
	RunID     string `json:"run_id"`
	AttemptID string `json:"attempt_id"`
	Name      string `json:"name"`
	SHA256    string `json:"sha256"`
	Size      int    `json:"size"`
}

func (s *SQLiteStore) Artifacts(ctx context.Context, run string) ([]Artifact, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,run_id,attempt_id,name,sha256,length(data) FROM artifacts WHERE run_id IN (SELECT id FROM runs WHERE id=? OR origin_id=?) ORDER BY rowid", run, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Artifact{}
	for rows.Next() {
		a := Artifact{RunID: run}
		if err = rows.Scan(&a.ID, &a.RunID, &a.AttemptID, &a.Name, &a.SHA256, &a.Size); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (s *SQLiteStore) Artifact(ctx context.Context, run, id string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, "SELECT data FROM artifacts WHERE run_id IN (SELECT id FROM runs WHERE id=? OR origin_id=?) AND id=?", run, run, id).Scan(&data)
	return data, err
}

func (s *SQLiteStore) AdmissionRequest(ctx context.Context, requestID string) (*Run, Snapshot, error) {
	var id string
	if err := s.db.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", requestID).Scan(&id); err != nil {
		return nil, Snapshot{}, err
	}
	return s.Load(ctx, id)
}

var ErrStaleExecution = errors.New("execution generation changed")

func (s *SQLiteStore) RequestCancel(ctx context.Context, id string) error {
	return s.RequestCancelGeneration(ctx, id, 0)
}

// RequestCancelGeneration fences delayed requests against a later resume. Zero
// selects the current generation for compatibility callers.
func (s *SQLiteStore) RequestCancelGeneration(ctx context.Context, id string, generation int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current int64
	if err = tx.QueryRowContext(ctx, "SELECT generation FROM runs WHERE id=?", id).Scan(&current); err != nil {
		return err
	}
	if generation != 0 && current != generation {
		return ErrStaleExecution
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO cancellations(run_id,requested_at) VALUES(?,?) ON CONFLICT DO NOTHING", id, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE executions SET cancellation_requested=1 WHERE run_id=? AND generation=(SELECT generation FROM runs WHERE id=?)", id, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO input_controls(run_id,canceled) VALUES(?,1) ON CONFLICT(run_id) DO UPDATE SET canceled=1,continuation=0", id); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM input_gates WHERE origin_id=? AND state IN ('pending','accepted')", id)
	if err != nil {
		return err
	}
	var gates []string
	for rows.Next() {
		var gate string
		if err = rows.Scan(&gate); err != nil {
			rows.Close()
			return err
		}
		gates = append(gates, gate)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, gate := range gates {
		g, loadErr := loadInput(ctx, tx, gate)
		if loadErr != nil {
			return loadErr
		}
		inputObservation(&g, "canceled", current)
		if err = writeInput(ctx, tx, g); err != nil {
			return err
		}
	}
	// Suspended children have no active effects to stop. Retire them with their
	// gates so retention cannot remain blocked by an unreachable waiting child.
	rows, err = tx.QueryContext(ctx, "SELECT record,generation,owner FROM runs WHERE origin_id=? AND status IN ('waiting','interrupted')", id)
	if err != nil {
		return err
	}
	var suspended []Run
	for rows.Next() {
		var r Run
		var b []byte
		if err = rows.Scan(&b, &r.Generation, &r.Owner); err == nil {
			err = decodeRunRecord(b, &r)
		}
		if err != nil {
			rows.Close()
			return err
		}
		suspended = append(suspended, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, r := range suspended {
		r.Status = RunStatusCanceled
		r.FinishedAt = time.Now().UTC()
		if err = saveRunTx(ctx, tx, &r); err != nil {
			return err
		}
	}
	if err = addEvent(ctx, tx, id, "run.cancellation_requested", map[string]string{"id": id}); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *SQLiteStore) CancellationRequested(ctx context.Context, id string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM cancellations WHERE run_id=?", id).Scan(&count)
	return count > 0, err
}

func schemaPhase(phase string) bool {
	return phase == "task_completed" || phase == "repair_admitted" || phase == "repair_completed"
}
func (s *SQLiteStore) RecordAttempt(ctx context.Context, a Attempt) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return err
	}
	if a.AgentTask != nil {
		if err = checkNativeHandleJobAdmission(ctx, tx, a.RunID, a.JobID); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, "UPDATE attempts SET record=? WHERE id=? AND run_id=? AND status='running'", b, a.ID, a.RunID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("attempt %s is no longer running", a.ID)
	}
	if err = addEvent(ctx, tx, a.RunID, "step."+a.Phase, a); err != nil {
		return err
	}
	return tx.Commit()
}

// Configure connection-local safety settings on every driver connection,
// including replacements after an I/O error or an idle-connection eviction.
func sqliteDSN(path string, readOnly bool) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "foreign_keys(1)")
	if readOnly {
		query.Set("mode", "ro")
	} else {
		query.Add("_pragma", "synchronous(FULL)")
	}
	u := url.URL{Scheme: "file", Path: absolute, RawQuery: query.Encode()}
	return u.String(), nil
}

// ConversationAttempt reads a turn receipt without admitting work. Ordered item
// retries share logical receipts, including after the conversation deadline.
func (s *SQLiteStore) ConversationAttempt(ctx context.Context, run, job, step string, iteration int, logical string) (Attempt, bool, error) {
	var data []byte
	var a Attempt
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, false, err
	}
	defer tx.Rollback()
	if err := checkFence(ctx, tx); err != nil {
		return a, false, err
	}
	if logical == "" {
		err = tx.QueryRowContext(ctx, "SELECT record FROM attempts WHERE run_id=? AND job_id=? AND step_id=? AND iteration=? ORDER BY number DESC LIMIT 1", run, job, step, iteration).Scan(&data)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT a.record FROM attempts a JOIN runs r ON r.id=a.run_id WHERE json_extract(CAST(r.snapshot AS TEXT),'$.metadata.iteration_logical_run_id')=? AND a.job_id=? AND a.step_id=? AND a.iteration=? ORDER BY a.rowid DESC LIMIT 1`, logical, job, step, iteration).Scan(&data)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	if err := decodeJSONWithNumbers(data, &a); err != nil {
		return a, false, err
	}
	return a, true, tx.Commit()
}

// Mutation callers select this explicitly, regardless of a supplied status or
// an earlier historical Load. An installed READ policy is never current proof.
func (s *SQLiteStore) currentNativePlanVerifier() NativePlanVerifier {
	verifier := s.nativePlanVerifier()
	if policy, ok := verifier.(retainedReadPolicy); ok {
		return policy.currentVerifier()
	}
	return verifier
}

// completedNativeHistory is a fresh, read-only completion proof, not execution
// authority. Unsupported shapes use CURRENT; inconsistent completed data fail.
func (s *SQLiteStore) completedNativeHistory(ctx context.Context, origin string) (string, bool, error) {
	type member struct {
		run  *Run
		snap Snapshot
	}
	members := map[string]member{}
	var rawRows []any
	rows, err := s.db.QueryContext(ctx, "SELECT id,origin_id,status,record,snapshot,generation,owner FROM runs WHERE id=? OR origin_id=? ORDER BY id", origin, origin)
	if err != nil {
		return "", false, err
	}
	for rows.Next() {
		var id, parent, status, owner string
		var record, snapshot []byte
		var generation int64
		if err := rows.Scan(&id, &parent, &status, &record, &snapshot, &generation, &owner); err != nil {
			rows.Close()
			return "", false, err
		}
		if len(members) >= MaxHelperFiles {
			rows.Close()
			return "", false, nativePlanInvalid()
		}
		run, snap, err := decodeNativePlanCheckpoint(record, snapshot, generation, owner, true)
		if err != nil || run.ID != id || run.OriginID != parent || parent != origin || status != run.Status {
			rows.Close()
			return "", false, nativePlanInvalid()
		}
		rawRows = append(rawRows, []any{id, parent, status, string(record), string(snapshot), generation, owner})
		members[id] = member{run, snap}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return "", false, err
	}
	root, ok := members[origin]
	if !ok {
		return "", false, nativePlanInvalid()
	}
	for _, m := range members {
		if m.run.Status != RunStatusSucceeded {
			return "", false, nil
		}
	}
	if root.snap.ReusableInvocation != nil {
		return "", false, nativePlanInvalid()
	}
	visited := map[string]bool{}
	var journalRows []any
	orderedJobs := 0
	var visit func(string, int) error
	visit = func(id string, orderedDepth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, ok := members[id]
		if !ok || visited[id] {
			return nativePlanInvalid()
		}
		visited[id] = true
		run, snap := m.run, m.snap
		workflow := snap.Definitions[run.WorkflowRef]
		if workflow == nil || len(run.Jobs) != len(workflow.Jobs) || run.StartedAt.IsZero() || run.FinishedAt.IsZero() || run.FinishedAt.Before(run.StartedAt) || run.Error != "" || run.FailureClass != "" {
			return nativePlanInvalid()
		}
		var inputCall *WorkflowCall
		if workflow.On.WorkflowCall != nil {
			inputCall = &WorkflowCall{Inputs: workflow.On.WorkflowCall.Inputs}
		}
		inputs, err := resolveInputs(inputCall, snap.Inputs, nil)
		if err != nil {
			return err
		}
		pure := &Executor{Roles: snap.Roles, packageBinding: snap.Package}
		if snap.Package != nil {
			pure.DefinitionRoot, err = s.AssetBundlePath(snap.Package.Assets)
			if err != nil {
				return err
			}
		}
		// Identity/guard expressions must be independent of credentials. Mapping
		// references are checked separately by the unchanged sealed envelope.
		nonsecret := func(value any, bare bool) error {
			return walkResultReferences(value, bare, func(path []string) error {
				if path[0] == "secrets" {
					return nativePlanInvalid()
				}
				return nil
			})
		}
		jobIDs := make([]string, 0, len(workflow.Jobs))
		for id := range workflow.Jobs {
			jobIDs = append(jobIDs, id)
		}
		sort.Strings(jobIDs)
		for _, jobID := range jobIDs {
			job := workflow.Jobs[jobID]
			result, ok := run.Jobs[jobID]
			if !ok || result.ID != jobID || job.Repeat != nil || result.Error != "" || result.FailureClass != "" || result.UnsafeFailureClass != "" || result.WorkerUnsafeFailureClass != "" || len(result.FailureIdentities) != 0 {
				return nativePlanInvalid()
			}
			needs := map[string]JobExecution{}
			admitted := true
			for _, dep := range job.Needs {
				previous, ok := run.Jobs[dep]
				if !ok {
					return nativePlanInvalid()
				}
				needs[dep] = previous
				if job.If == "" && previous.Status != RunStatusSucceeded {
					admitted = false
				}
			}
			if nonsecret(job.If, true) != nil {
				return nativePlanInvalid()
			}
			ec := expressionContext{Package: pure.packageContext(), Inputs: inputs, Event: snap.Event, Needs: needs, Metadata: snap.Metadata, Iteration: map[string]any{"number": 1, "previous": map[string]any{}}}
			allowed, err := evalIf(job.If, ec)
			if err != nil {
				return err
			}
			admitted = admitted && allowed
			if (result.Status == RunStatusSkipped) != !admitted {
				return nativePlanInvalid()
			}
			if job.ForEach != nil {
				if orderedDepth >= 3 || job.ForEach.ConcurrencyExpression != "" || job.ForEach.Concurrency == nil || *job.ForEach.Concurrency != 1 || job.Uses == "" {
					return nativePlanInvalid()
				}
				if result.Status == RunStatusSkipped {
					if result.Complete || len(result.Items) != 0 || len(result.Iterations) != 0 || len(result.Steps) != 0 || result.ChildRunID != "" || !JSONValuesEqual(result.Outputs, map[string]any{"items": []any{}, "complete": false}) {
						return nativePlanInvalid()
					}
					continue
				}
				if result.Status != RunStatusSucceeded || !result.Complete || len(result.Items) != 1 || len(result.Iterations) != 0 || len(result.Steps) != 0 || result.ChildRunID != "" {
					return nativePlanInvalid()
				}
				var planRaw []byte
				if err := s.db.QueryRowContext(ctx, "SELECT record FROM iteration_plans WHERE run_id=? AND job_id=?", id, jobID).Scan(&planRaw); err != nil {
					return err
				}
				var plan IterationPlan
				if nativePlanStrictJSON(planRaw, &plan) != nil {
					return nativePlanInvalid()
				}
				if plan.RunID != id || plan.JobID != jobID || len(plan.Items) != 1 || plan.ResolvedBound != 0 {
					return nativePlanInvalid()
				}
				// iterationPlan interprets only a top-level Items string; nested
				// strings inside a literal array/object are payload data.
				if text, ok := job.ForEach.Items.(string); ok && nonsecret(text, false) != nil {
					return nativePlanInvalid()
				}
				if nonsecret(job.ForEach.Key, true) != nil || nonsecret(job.With, false) != nil {
					return nativePlanInvalid()
				}
				// Canonical snapshot decoding does not establish call closure.
				// Check it before iterationPlan dereferences the target definition.
				ref, err := CanonicalLocalRef(job.Uses)
				if err != nil || snap.Definitions[ref] == nil {
					return nativePlanInvalid()
				}
				// Only owned references are projected into local forwarded names;
				// no credential value is loaded to validate required-name presence.
				references := map[string]string{}
				for name, reference := range snap.SecretRefs {
					references[name] = reference
				}
				for name, original := range snap.CredentialAliases {
					reference, ok := snap.SecretRefs[original]
					if !ok || reference == "" {
						return nativePlanInvalid()
					}
					references[name] = reference
				}
				req := RunRequest{runID: id, Ref: run.WorkflowRef, Metadata: snap.Metadata, Event: snap.Event, Execution: snap.Execution, actionContracts: snap.ActionContracts, Secrets: references}
				expected, err := pure.iterationPlan(jobID, job, inputs, req, needs, snap.Definitions)
				if err != nil {
					return err
				}
				if !JSONValuesEqual(plan, expected) {
					return nativePlanInvalid()
				}
				orderedJobs++
				journalRows = append(journalRows, []any{id, jobID, string(planRaw)})
				ir, err := s.db.QueryContext(ctx, "SELECT item_key,number,phase,record FROM iteration_attempts WHERE run_id=? AND job_id=? ORDER BY phase", id, jobID)
				if err != nil {
					return err
				}
				phases := map[string]IterationItemResult{}
				for ir.Next() {
					var key, phase string
					var attempt int
					var raw []byte
					if err := ir.Scan(&key, &attempt, &phase, &raw); err != nil {
						ir.Close()
						return err
					}
					var item IterationItemResult
					if nativePlanStrictJSON(raw, &item) != nil || item.Key != key || attempt != 1 || item.Attempt != 1 || item.Number != 1 || item.Key != plan.Items[0].Key || item.PlanFingerprint != plan.Fingerprint || item.Fingerprint != iterationResultHash(item) {
						ir.Close()
						return nativePlanInvalid()
					}
					if _, ok := phases[phase]; ok {
						ir.Close()
						return nativePlanInvalid()
					}
					phases[phase] = item
					journalRows = append(journalRows, []any{id, jobID, key, attempt, phase, string(raw)})
				}
				if err := errors.Join(ir.Err(), ir.Close()); err != nil {
					return err
				}
				admitted, aok := phases["admitted"]
				completed, cok := phases["result"]
				if len(phases) != 2 || !aok || !cok || admitted.Status != "pending" || len(admitted.Jobs) != 0 || len(admitted.Outputs) != 0 || admitted.Error != "" || admitted.FailureClass != "" || completed.Status != "completed" || completed.Error != "" || completed.FailureClass != "" || admitted.ChildID != completed.ChildID {
					return nativePlanInvalid()
				}
				childID := iterationChildID(id, jobID, plan.Items[0].Key, 1)
				child, ok := members[childID]
				// The empty typed call-input map is omitted from Snapshot JSON.
				// Preserve strict equality for every nonempty input map.
				sameInputs := len(child.snap.Inputs) == 0 && len(plan.Items[0].Inputs) == 0 || JSONValuesEqual(child.snap.Inputs, plan.Items[0].Inputs)
				if !ok || completed.ChildID != childID || child.snap.ReusableInvocation != nil || !sameInputs || !JSONValuesEqual(completed.Jobs, child.run.Jobs) || !JSONValuesEqual(completed.Outputs, child.run.Outputs) || !JSONValuesEqual(result.Items[0], completed) {
					return nativePlanInvalid()
				}
				ancestors, _ := snap.Metadata["iteration_ancestors"].([]any)
				wantAncestors := append(append([]any{}, ancestors...), childID)
				logical := nativeString(snap.Metadata, "iteration_logical_run_id")
				if logical == "" {
					logical = id
				}
				if !JSONValuesEqual(child.snap.Metadata["iteration_ancestors"], wantAncestors) || nativeString(child.snap.Metadata, "iteration_logical_run_id") != actionHash([]any{logical, jobID, plan.Items[0].Key}) {
					return nativePlanInvalid()
				}
				if child.run.WorkflowRef != ref {
					return nativePlanInvalid()
				}
				// Item.Outputs is omitted when empty in its typed checkpoint, whereas
				// executeForEach projects the initialized empty map into parent outputs.
				items := iterationItemsValue(result.Items)
				for i, item := range items {
					projection := item.(map[string]any)
					if len(result.Items[i].Outputs) == 0 {
						projection["outputs"] = map[string]any{}
					}
				}
				if !JSONValuesEqual(result.Outputs, map[string]any{"items": items, "complete": true}) {
					return nativePlanInvalid()
				}
				if err := visit(childID, orderedDepth+1); err != nil {
					return err
				}
				continue
			}
			if len(result.Items) != 0 || len(result.Iterations) != 1 {
				return nativePlanInvalid()
			}
			it := result.Iterations[0]
			if it.Number != initialJobIteration || it.Status != result.Status || it.Error != result.Error || !JSONValuesEqual(it.Outputs, result.Outputs) || !JSONValuesEqual(it.Steps, result.Steps) {
				return nativePlanInvalid()
			}
			if result.Status == RunStatusSkipped {
				if len(result.Steps) != 0 || result.ChildRunID != "" || len(result.ChildJobs) != 0 || len(result.Outputs) != 0 {
					return nativePlanInvalid()
				}
				continue
			}
			if result.Status != RunStatusSucceeded || result.Error != "" || result.FailureClass != "" {
				return nativePlanInvalid()
			}
			if job.Uses != "" {
				child, ok := members[result.ChildRunID]
				edge := child.snap.ReusableInvocation
				ref, err := CanonicalLocalRef(job.Uses)
				if !ok || err != nil || edge == nil || edge.ParentRunID != id || edge.JobID != jobID || edge.Iteration != 1 || result.ChildRunID != reusableChildID(id, jobID, 1) || child.run.WorkflowRef != ref || !JSONValuesEqual(result.ChildJobs, child.run.Jobs) || !JSONValuesEqual(result.Outputs, child.run.Outputs) {
					return nativePlanInvalid()
				}
				if err := visit(result.ChildRunID, orderedDepth); err != nil {
					return err
				}
			} else {
				if result.ChildRunID != "" || len(result.Steps) != len(job.Steps) {
					return nativePlanInvalid()
				}
				ec.Steps = map[string]StepExecution{}
				for index, step := range job.Steps {
					step.ID = stepID(step, index)
					form := describeStep(step)
					if form.Kind == stepBlock || form.Kind == stepConversation || form.Kind == stepInputWait || form.Lifecycle || form.Checklist {
						return nativePlanInvalid()
					}
					st, ok := result.Steps[step.ID]
					if !ok || st.ID != step.ID || st.Error != "" || st.FailureClass != "" || st.UnsafeFailureClass != "" || st.WorkerUnsafeFailureClass != "" || len(st.FailureIdentities) != 0 || st.Lifecycle != nil || !JSONValuesEqual(st.Reuse, step.Reuse) {
						return nativePlanInvalid()
					}
					if nonsecret(step.If, true) != nil {
						return nativePlanInvalid()
					}
					allowed, err := evalIf(step.If, ec)
					if err != nil || (st.Status == RunStatusSkipped) != !allowed {
						return nativePlanInvalid()
					}
					// Reuse is declared source provenance, not a cached execution.
					// Match it above, then validate admitted bindings against only
					// prior results, as the original executor does before execution.
					if allowed && step.Reuse != nil {
						if nonsecret(reuseBindings(step), false) != nil || validateReuseBindings(step, ec) != nil {
							return nativePlanInvalid()
						}
					}
					ec.Steps[step.ID] = st
					if st.Status == RunStatusSkipped {
						if st.AttemptID != "" || len(st.Outputs) != 0 || !st.StartedAt.IsZero() || !st.FinishedAt.IsZero() {
							return nativePlanInvalid()
						}
						continue
					}
					if st.Status != RunStatusSucceeded || st.StartedAt.IsZero() || st.FinishedAt.IsZero() || st.FinishedAt.Before(st.StartedAt) || st.Error != "" || st.FailureClass != "" || st.Lifecycle != nil {
						return nativePlanInvalid()
					}
				}
			}
		}
		return nil
	}
	if err := visit(origin, 0); err != nil {
		return "", false, err
	}
	if len(visited) != len(members) {
		return "", false, nativePlanInvalid()
	}
	var plans, attempts int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM iteration_plans p JOIN runs r ON r.id=p.run_id WHERE r.id=? OR r.origin_id=?", origin, origin).Scan(&plans); err != nil {
		return "", false, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM iteration_attempts p JOIN runs r ON r.id=p.run_id WHERE r.id=? OR r.origin_id=?", origin, origin).Scan(&attempts); err != nil {
		return "", false, err
	}
	if plans != orderedJobs || attempts != 2*orderedJobs {
		return "", false, nativePlanInvalid()
	}
	return actionHash([]any{rawRows, journalRows}), true, nil
}
