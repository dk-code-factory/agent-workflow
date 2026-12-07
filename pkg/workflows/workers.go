package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"log/slog"
	"sync"
	"time"
)

type WorkerAccess struct {
	Cleanup   string `json:"cleanup_guarantee,omitempty"`
	Container bool   `json:"container"`
	Writable  bool   `json:"writable"`
	Workspace string `json:"workspace,omitempty"`
}

type Worker struct {
	Skill         *SkillInvocation `json:"skill,omitempty"`
	SkillEvidence *SkillEvidence   `json:"skill_evidence,omitempty"`
	// SkillTurnUncertain is set atomically with admission, before provider work.
	// A native consumption receipt does not reconcile an interrupted turn's effects.
	SkillTurnUncertain     bool                          `json:"skill_turn_uncertain,omitempty"`
	SkillActiveMessageID   string                        `json:"skill_active_message_id,omitempty"`
	SkillChildPermits      []SkillChildPermit            `json:"skill_child_permits,omitempty"`
	TaskWorkspace          string                        `json:"task_workspace,omitempty"`
	Definition             *AgentDefinition              `json:"agent_definition,omitempty"`
	SessionOwnerID         string                        `json:"session_owner_id,omitempty"`
	FailureAcknowledgement *WorkerFailureAcknowledgement `json:"failure_acknowledgement,omitempty"`
	MaxWorkers             int                           `json:"max_workers"`
	CreatorInvocation      string                        `json:"creator_invocation,omitempty"`
	ToolGrants             []ToolGrant                   `json:"mcp_grants"`
	FailureGeneration      int64                         `json:"failure_generation,omitempty"`
	FailureClass           string                        `json:"failure_class,omitempty"`
	Access                 WorkerAccess                  `json:"access"`
	MaxQueued              int                           `json:"max_queued"`
	MaxDepth               int                           `json:"max_depth"`
	TurnDuration           time.Duration                 `json:"turn_duration"`
	MaxOutput              int                           `json:"max_output"`
	ID                     string                        `json:"id"`
	RunID                  string                        `json:"run_id"`
	ParentID               string                        `json:"parent_id,omitempty"`
	Role                   string                        `json:"role"`
	Status                 string                        `json:"status"`
	SessionID              string                        `json:"session_id,omitempty"`
	Tools                  []string                      `json:"tools"`
	Remaining              int                           `json:"remaining_turns"`
	TaskTurns              int                           `json:"task_turns,omitempty"`
	Depth                  int                           `json:"depth"`
	Error                  string                        `json:"error,omitempty"`
}
type WorkerMessage struct {
	TaskAttemptID          string                        `json:"task_attempt_id,omitempty"`
	Input                  any                           `json:"input,omitempty"`
	Output                 *AgentOutputContract          `json:"output,omitempty"`
	Model                  string                        `json:"model,omitempty"`
	RepairOnly             bool                          `json:"repair_only,omitempty"`
	FailureAcknowledgement *WorkerFailureAcknowledgement `json:"failure_acknowledgement,omitempty"`
	Generation             int64                         `json:"execution_generation,omitempty"`
	FailureClass           string                        `json:"failure_class,omitempty"`
	QueueTimeMS            int64                         `json:"queue_time_ms,omitempty"`
	UnsafeFailureClass     string                        `json:"unsafe_failure_class,omitempty"`
	ID                     string                        `json:"id"`
	WorkerID               string                        `json:"worker_id"`
	RequestID              string                        `json:"request_id"`
	Sequence               int                           `json:"sequence"`
	Status                 string                        `json:"status"`
	Prompt                 string                        `json:"prompt"`
	Result                 SessionResult                 `json:"result,omitempty"`
	Error                  string                        `json:"error,omitempty"`
	EnqueuedAt             time.Time                     `json:"enqueued_at"`
	StartedAt              time.Time                     `json:"started_at,omitempty"`
	FinishedAt             time.Time                     `json:"finished_at,omitempty"`
}
type WorkerSpec struct {
	Skill             *SkillInvocation `json:"-"`
	TaskWorkspace     string           `json:"-"`
	Definition        *AgentDefinition `json:"-"`
	Owner             string           `json:"-"`
	CreatorInvocation string           `json:"-"`
	Boundary          *ToolInvocation  `json:"-"`
	ToolGrants        []ToolGrant      `json:"mcp_grants,omitempty"`
	// StableID is controller-only and never accepted from a provider wire frame.
	StableID string   `json:"-"`
	RunID    string   `json:"run_id"`
	ParentID string   `json:"parent_id,omitempty"`
	Role     string   `json:"role"`
	Tools    []string `json:"tools,omitempty"`
	Turns    int      `json:"turns,omitempty"`
}
type WorkerLimits struct {
	MaxWorkers   int
	MaxDepth     int
	MaxQueued    int
	MaxTurns     int
	TurnDuration time.Duration
	MaxOutput    int
}

func DefaultWorkerLimits() WorkerLimits {
	return WorkerLimits{MaxWorkers: 64, MaxDepth: 8, MaxQueued: 64, MaxTurns: 32, TurnDuration: 30 * time.Minute, MaxOutput: 16 << 20}
}

// WorkerLimitsWithDefaults shares Init's exact zero-value normalization with
// before-effects execution-envelope verification. It performs no runtime work.
func WorkerLimitsWithDefaults(limits WorkerLimits) WorkerLimits {
	defaults := DefaultWorkerLimits()
	if limits.MaxWorkers == 0 {
		limits.MaxWorkers = defaults.MaxWorkers
	}
	if limits.MaxDepth == 0 {
		limits.MaxDepth = defaults.MaxDepth
	}
	if limits.MaxQueued == 0 {
		limits.MaxQueued = defaults.MaxQueued
	}
	if limits.MaxTurns == 0 {
		limits.MaxTurns = defaults.MaxTurns
	}
	if limits.TurnDuration == 0 {
		limits.TurnDuration = defaults.TurnDuration
	}
	if limits.MaxOutput == 0 {
		limits.MaxOutput = defaults.MaxOutput
	}
	return limits
}

// WorkerFactory resolves the admitted role snapshot and credentials, then applies
// the requested tool subset. It must reject policies the backend cannot enforce.
type WorkerFactory func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error)
type WorkerManager struct {
	taskSecrets    map[string]map[string]string
	AdmissionReady func(context.Context) error
	Store          *SQLiteStore
	Factory        WorkerFactory
	Slots          chan struct{}
	Capacity       *Capacity
	BindTools      ToolBinder
	Limits         WorkerLimits
	mu             sync.Mutex
	active         map[string]context.CancelFunc
	activeRuns     map[string]string
	done           map[string]chan struct{}
	wake           chan struct{}
	wg             sync.WaitGroup
	waitMu         sync.Mutex
	waitChanged    chan struct{}
	recoveryMu     sync.Mutex
	recoveryAfter  int64
}

func (m *WorkerManager) Init(ctx context.Context) error {
	if m.Capacity != nil {
		if m.Slots == nil {
			m.Slots = m.Capacity.Slots
		} else if m.Slots != m.Capacity.Slots {
			return fmt.Errorf("worker capacity and compatibility slots must share one boundary")
		}
	}
	if m.Factory == nil {
		return fmt.Errorf("worker factory is required")
	}
	m.Limits = WorkerLimitsWithDefaults(m.Limits)
	if m.Limits.MaxWorkers < 1 || m.Limits.MaxDepth < 1 || m.Limits.MaxQueued < 1 || m.Limits.MaxTurns < 1 || m.Limits.TurnDuration < 0 || m.Limits.MaxOutput < 1 {
		return fmt.Errorf("worker limits must be positive")
	}
	if m.Slots != nil && cap(m.Slots) == 0 {
		return fmt.Errorf("worker execution capacity must be positive")
	}
	if m.Slots == nil {
		m.Slots = make(chan struct{}, 4)
	}
	if m.Capacity == nil {
		m.Capacity = &Capacity{Slots: m.Slots}
	}
	m.active = map[string]context.CancelFunc{}
	m.activeRuns = map[string]string{}
	m.done = map[string]chan struct{}{}
	m.wake = make(chan struct{}, 1)
	m.waitChanged = make(chan struct{})

	// Acknowledged queued messages remain queued. A turn interrupted by owner loss
	// requires explicit acknowledgement before later mailbox entries can execute.
	workers, err := m.List(ctx, "")
	if err != nil {
		return err
	}
	for _, w := range workers {
		if w.Status == RunStatusRunning {
			w.Status = RunStatusNeedsAttention
			w.Error = "owner stopped during provider turn"
			if err = m.saveWorker(ctx, w); err != nil {
				return err
			}
		}
	}
	return nil
}
func (m *WorkerManager) saveWorker(ctx context.Context, w Worker) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	_, err = m.Store.db.ExecContext(ctx, "UPDATE workers SET status=?,record=? WHERE id=?", w.Status, b, w.ID)
	if err == nil {
		m.notifyWaiters()
	}
	return err
}

// Producer failures obey the same owner fence as progress and completion.
func (m *WorkerManager) saveWorkerOwned(ctx context.Context, w Worker, expectedStatus string) error {
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=? AND status=?", w.ID, w.RunID, expectedStatus).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		// Cancellation or another admission already changed this worker.
		return nil
	} else if err != nil {
		return err
	}
	var current Worker
	if err = decodeJSONWithNumbers(raw, &current); err != nil {
		return err
	}
	// Child admission can debit Remaining without changing status. Preserve
	// those budgets and all other concurrently retained evidence.
	current.Status, current.Error = w.Status, w.Error
	current.FailureClass, current.FailureGeneration = w.FailureClass, w.FailureGeneration
	current.FailureAcknowledgement = w.FailureAcknowledgement
	b, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE workers SET status=?,record=? WHERE id=?", current.Status, b, current.ID); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		m.notifyWaiters()
	}
	return err
}
func (m *WorkerManager) Get(ctx context.Context, run, id string) (Worker, error) {
	var b []byte
	var w Worker
	err := m.Store.db.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=?", id, run).Scan(&b)
	if err != nil {
		return w, err
	}
	err = decodeJSONWithNumbers(b, &w)
	return w, err
}
func (m *WorkerManager) List(ctx context.Context, run string) ([]Worker, error) {
	rows, err := m.Store.db.QueryContext(ctx, "SELECT record FROM workers WHERE run_id=? OR ?='' ORDER BY rowid", run, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Worker{}
	for rows.Next() {
		var b []byte
		var w Worker
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		if err = decodeJSONWithNumbers(b, &w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
func subset(child, parent []string) bool {
	set := map[string]bool{}
	for _, p := range parent {
		set[p] = true
	}
	for _, c := range child {
		if !set[c] {
			return false
		}
	}
	return true
}
func (m *WorkerManager) Spawn(ctx context.Context, spec WorkerSpec) (Worker, error) {
	if err := validateNativeTaskEffort(spec.Definition); err != nil {
		return Worker{}, err
	}
	if spec.Definition != nil && spec.Definition.NativeEffortProfile != "" && spec.Skill != nil {
		return Worker{}, fmt.Errorf("native high effort cannot invoke supplied skills")
	}
	if err := validateNativeTaskPolicy(spec.Definition); err != nil {
		return Worker{}, err
	}
	if spec.Definition != nil && spec.Definition.NativePolicy != nil {
		if spec.Skill != nil || len(spec.ToolGrants) != 0 {
			return Worker{}, fmt.Errorf("native read-only tasks cannot add skills or broker grants")
		}
		if spec.Tools != nil && actionHash(spec.Tools) != actionHash(spec.Definition.NativePolicy.NativeTools) {
			return Worker{}, fmt.Errorf("%w: native task tool ceiling changed", ErrActionIntegrity)
		}
		spec.Tools = append([]string{}, spec.Definition.NativePolicy.NativeTools...)
		spec.ToolGrants = []ToolGrant{}
	}
	run, snapshot, err := m.Store.Load(ctx, spec.RunID)
	if err != nil {
		return Worker{}, err
	}
	if origin := nativeString(snapshot.Metadata, "origin_run_id"); origin != "" && origin != spec.RunID {
		return Worker{}, fmt.Errorf("workers belong to originating run %s", origin)
	}
	if run.Status != RunStatusRunning {
		return Worker{}, fmt.Errorf("workers require an active originating run")
	}
	if spec.Owner != "" && spec.Owner != run.Owner {
		return Worker{}, fmt.Errorf("parent execution ownership changed")
	}
	// Preserve existing stable receipts and their normal factory/policy checks.
	// A pure Cancel denial is deferred to the transactional new-admission guard.
	admissionErr := m.Store.CheckWorkerAdmission(ctx, spec.RunID)
	if admissionErr != nil && !onlyError(admissionErr, ErrExternalInputCanceled) {
		return Worker{}, admissionErr
	}
	runner, tools, _, err := m.Factory(ctx, spec.RunID, spec.Role, spec.Tools)
	if err != nil {
		return Worker{}, err
	}
	parentWorkspace := spec.TaskWorkspace
	var parentPolicy *Worker
	if spec.Boundary != nil {
		parentWorkspace = spec.Boundary.Access.Workspace
	} else if spec.ParentID != "" {
		parent, err := m.Get(ctx, spec.RunID, spec.ParentID)
		if err != nil {
			return Worker{}, err
		}
		parentWorkspace = parent.Access.Workspace
		parentPolicy = &parent
	}
	if parentWorkspace != "" {
		runner, err = scopeWorker(runner, spec.Role, parentWorkspace)
		if err != nil {
			return Worker{}, err
		}
	}
	caps, err := runner.Capabilities(spec.Role)
	if err != nil {
		return Worker{}, err
	}
	if !caps.Sessions || !caps.Resume {
		return Worker{}, fmt.Errorf("role backend does not support durable sessions")
	}
	if spec.Definition != nil {
		if selector, ok := runner.(interface{ NativeTaskRole() string }); ok && spec.Role != selector.NativeTaskRole() {
			return Worker{}, fmt.Errorf("%w: native task runtime role binding changed", ErrActionIntegrity)
		}
		validator, ok := runner.(NativeTaskRunner)
		if !ok {
			return Worker{}, fmt.Errorf("native agent tasks require an admitted native runtime")
		}
		admitted, err := validator.AdmitNativeTask(spec.Definition)
		if err != nil {
			return Worker{}, err
		}
		if actionHash(admitted) != actionHash(spec.Definition) {
			return Worker{}, fmt.Errorf("%w: effective native agent settings changed", ErrActionIntegrity)
		}
	} else if !caps.ManagedPolicy {
		return Worker{}, fmt.Errorf("role backend cannot enforce engine-owned worker policy")
	}
	if spec.Skill != nil {
		validator, ok := runner.(SkillTaskRunner)
		if !ok {
			return Worker{}, fmt.Errorf("runtime cannot admit skills")
		}
		admitted, err := validator.AdmitSkillTask(spec.Skill)
		if err != nil {
			return Worker{}, err
		}
		if actionHash(admitted) != actionHash(spec.Skill) {
			return Worker{}, fmt.Errorf("%w: skill controls changed", ErrActionIntegrity)
		}
	}
	access := WorkerAccess{Writable: true}
	if source, ok := runner.(interface {
		WorkerAccess(string) (WorkerAccess, error)
	}); ok {
		access, err = source.WorkerAccess(spec.Role)
		if err != nil {
			return Worker{}, err
		}
	}
	policy := m.Limits
	if source, ok := runner.(interface {
		WorkerLimits(string) (WorkerLimits, error)
	}); ok {
		roleLimits, err := source.WorkerLimits(spec.Role)
		if err != nil {
			return Worker{}, err
		}
		policy = capWorkerLimits(policy, roleLimits)
	}
	if spec.Boundary != nil {
		policy = capWorkerLimits(policy, spec.Boundary.Limits)
	}
	if parentPolicy != nil {
		cursor := *parentPolicy
		for ancestors := 0; ancestors <= m.Limits.MaxDepth; ancestors++ {
			if cursor.MaxWorkers > 0 {
				policy = capWorkerLimits(policy, WorkerLimits{MaxWorkers: cursor.MaxWorkers})
				break
			}
			// Older rows did not materialize this count limit. Reconstruct it
			// from the unchanged admitted roles along the bounded parent chain.
			if source, ok := runner.(interface {
				WorkerLimits(string) (WorkerLimits, error)
			}); ok {
				limits, err := source.WorkerLimits(cursor.Role)
				if err != nil {
					return Worker{}, err
				}
				policy = capWorkerLimits(policy, WorkerLimits{MaxWorkers: limits.MaxWorkers})
			}
			if cursor.ParentID == "" {
				break
			}
			var err error
			cursor, err = m.Get(ctx, spec.RunID, cursor.ParentID)
			if err != nil {
				return Worker{}, err
			}
		}
	}
	turns, err := ResolveWorkerTurns(spec.Turns, policy.MaxTurns)
	if err != nil {
		return Worker{}, err
	}
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return Worker{}, err
	}
	defer tx.Rollback()
	if spec.StableID != "" {
		var b []byte
		lookupErr := tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=?", spec.StableID, spec.RunID).Scan(&b)
		if lookupErr == nil {
			var existing Worker
			if err = decodeJSONWithNumbers(b, &existing); err != nil {
				return Worker{}, err
			}
			if admissionErr != nil && (existing.ParentID != spec.ParentID || existing.CreatorInvocation != spec.CreatorInvocation) {
				return Worker{}, fmt.Errorf("stable worker creator identity changed")
			}
			if existing.Role != spec.Role || existing.TaskWorkspace != spec.TaskWorkspace || (spec.Definition != nil && spec.Turns != 0 && existing.TaskTurns != spec.Turns) || actionHash(existing.Definition) != actionHash(spec.Definition) || actionHash(existing.Skill) != actionHash(spec.Skill) {
				return Worker{}, fmt.Errorf("%w: agent binding changed", ErrActionIntegrity)
			}
			return existing, nil
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			return Worker{}, lookupErr
		}
	}
	if err = checkEffectAdmission(ctx, tx, spec.RunID); err != nil {
		return Worker{}, err
	}
	if spec.ParentID != "" {
		if err = checkNativeHandleWorkerAdmission(ctx, tx, spec.ParentID); err != nil {
			return Worker{}, err
		}
	}
	var currentGeneration int64
	var currentStatus string
	var currentOwner string
	if err = tx.QueryRowContext(ctx, "SELECT generation,status,owner FROM runs WHERE id=?", spec.RunID).Scan(&currentGeneration, &currentStatus, &currentOwner); err != nil {
		return Worker{}, err
	}
	if currentGeneration != run.Generation || currentStatus != RunStatusRunning {
		return Worker{}, fmt.Errorf("origin execution changed before worker admission")
	}
	var finalizing bool
	if err = tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", spec.RunID, currentGeneration).Scan(&finalizing); err != nil {
		return Worker{}, err
	}
	if finalizing {
		return Worker{}, fmt.Errorf("originating execution is finalizing")
	}
	if spec.Owner != "" && spec.Owner != currentOwner {
		return Worker{}, fmt.Errorf("parent execution ownership changed before worker admission")
	}
	grants := make([]ToolGrant, 0)
	if source, ok := runner.(interface {
		ToolPolicy(string) ([]ToolGrant, []ToolDefinition)
	}); ok {
		grants, _ = source.ToolPolicy(spec.Role)
	}
	if spec.ToolGrants != nil {
		if !grantSubset(spec.ToolGrants, grants) {
			return Worker{}, fmt.Errorf("MCP grants exceed role policy")
		}
		grants = spec.ToolGrants
	}
	if spec.Boundary != nil {
		boundary := spec.Boundary
		if boundary.RunID != spec.RunID || boundary.Generation != run.Generation {
			return Worker{}, fmt.Errorf("workflow parent execution changed")
		}
		grants = intersectGrants(grants, boundary.Grants)
		if !subset(tools, boundary.NativeTools) {
			return Worker{}, fmt.Errorf("child native tools exceed workflow parent policy")
		}
		if !childAccessAllowed(boundary.Access, access) {
			return Worker{}, fmt.Errorf("child execution boundary exceeds workflow parent policy")
		}
		remaining := boundary.Limits.MaxTurns
		if remaining == 0 {
			remaining = m.Limits.MaxTurns
		}
		var prior int
		lookupErr := tx.QueryRowContext(ctx, "SELECT remaining FROM invocation_grants WHERE run_id=? AND invocation_id=?", run.ID, boundary.InvocationID).Scan(&prior)
		if lookupErr == nil {
			remaining = prior
		} else if !errors.Is(lookupErr, sql.ErrNoRows) {
			return Worker{}, lookupErr
		}
		if spec.Turns == 0 && turns > remaining {
			turns = remaining
		}
		if turns > remaining {
			return Worker{}, fmt.Errorf("workflow parent turn grant exhausted")
		}
		if turns < 1 {
			return Worker{}, fmt.Errorf("workflow parent turn grant exhausted")
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO invocation_grants VALUES(?,?,?) ON CONFLICT(run_id,invocation_id) DO UPDATE SET remaining=excluded.remaining", run.ID, boundary.InvocationID, remaining-turns); err != nil {
			return Worker{}, err
		}
	}
	var total int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM workers WHERE run_id=?", spec.RunID).Scan(&total); err != nil {
		return Worker{}, err
	}
	if total >= m.Limits.MaxWorkers {
		return Worker{}, fmt.Errorf("worker limit exhausted")
	}
	var roleTotal int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM workers WHERE run_id=? AND role=?", spec.RunID, spec.Role).Scan(&roleTotal); err != nil {
		return Worker{}, err
	}
	if roleTotal >= policy.MaxWorkers {
		return Worker{}, fmt.Errorf("role worker limit exhausted")
	}
	depth := 0
	if spec.Boundary != nil {
		depth = 1
		if depth > policy.MaxDepth {
			return Worker{}, fmt.Errorf("child exceeds parent depth")
		}
	}
	if spec.ParentID != "" {
		var b []byte
		var parent Worker
		if err = tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=?", spec.ParentID, spec.RunID).Scan(&b); err != nil {
			return Worker{}, fmt.Errorf("parent is outside originating run")
		}
		if err = decodeJSONWithNumbers(b, &parent); err != nil {
			return Worker{}, err
		}
		if parent.Status == "closed" {
			return Worker{}, fmt.Errorf("parent is closed")
		}
		if spec.ToolGrants == nil {
			grants = intersectGrants(grants, parent.ToolGrants)
		} else if !grantSubset(grants, parent.ToolGrants) {
			return Worker{}, fmt.Errorf("child MCP grants exceed parent policy")
		}
		if !childAccessAllowed(parent.Access, access) {
			return Worker{}, fmt.Errorf("child execution boundary exceeds parent policy")
		}
		depth = parent.Depth + 1
		policy = capWorkerLimits(policy, WorkerLimits{MaxDepth: parent.MaxDepth, MaxQueued: parent.MaxQueued, TurnDuration: parent.TurnDuration, MaxOutput: parent.MaxOutput})
		if spec.Turns == 0 && turns > parent.Remaining {
			turns = parent.Remaining
		}
		if turns < 1 || depth > policy.MaxDepth || !subset(tools, parent.Tools) || turns > parent.Remaining {
			return Worker{}, fmt.Errorf("child exceeds parent permissions, depth, or remaining budget")
		}
		parent.Remaining -= turns
		b, _ = json.Marshal(parent)
		if _, err = tx.ExecContext(ctx, "UPDATE workers SET record=? WHERE id=?", b, parent.ID); err != nil {
			return Worker{}, err
		}
	}
	w := Worker{Skill: spec.Skill, TaskWorkspace: spec.TaskWorkspace, Definition: spec.Definition, Access: access, MaxQueued: policy.MaxQueued, MaxDepth: policy.MaxDepth, TurnDuration: policy.TurnDuration, MaxOutput: policy.MaxOutput, ID: randomID(), RunID: spec.RunID, ParentID: spec.ParentID, Role: spec.Role, Status: "idle", Tools: tools, Remaining: turns, Depth: depth}
	if spec.Definition != nil {
		w.TaskTurns = turns
	}
	w.ToolGrants = grants
	w.MaxWorkers = policy.MaxWorkers
	w.CreatorInvocation = spec.CreatorInvocation
	if spec.StableID != "" {
		w.ID = spec.StableID
	}
	b, _ := json.Marshal(w)
	if _, err = tx.ExecContext(ctx, "INSERT INTO workers(id,run_id,parent_id,role,status,record) VALUES(?,?,?,?,?,?)", w.ID, w.RunID, w.ParentID, w.Role, w.Status, b); err != nil {
		return w, err
	}
	if err = addEvent(ctx, tx, w.RunID, "worker.spawned", w); err != nil {
		return w, err
	}
	return w, tx.Commit()
}
func (m *WorkerManager) Send(ctx context.Context, run, id, requestID, prompt string) (WorkerMessage, error) {
	return m.sendTask(ctx, run, id, requestID, AgentRequest{Prompt: prompt})
}

func (m *WorkerManager) sendTask(ctx context.Context, run, id, requestID string, task AgentRequest) (WorkerMessage, error) {
	prompt := task.Prompt
	if requestID == "" || len(requestID) > 128 {
		return WorkerMessage{}, fmt.Errorf("request_id required (max 128 bytes); prompt limit is 1 MiB")
	}
	if _, err := AgentTaskPrompt(prompt, task.Input); err != nil {
		return WorkerMessage{}, err
	}
	w, err := m.Get(ctx, run, id)
	if err != nil {
		return WorkerMessage{}, err
	}
	if w.Definition != nil && w.Definition.NativeEffortProfile != "" {
		if err := validateNativeTaskEffort(w.Definition); err != nil {
			return WorkerMessage{}, err
		}
		if task.InvocationID == "" || task.RepairOnly || task.Skill != nil || task.Output != nil && task.Output.RepairAttempts > 0 || task.Model != "" && task.Model != w.Definition.Model || task.Definition != nil && actionHash(task.Definition) != actionHash(w.Definition) {
			return WorkerMessage{}, fmt.Errorf("%w: original native high effort task binding changed", ErrActionIntegrity)
		}
	}
	if w.Definition != nil && w.Definition.NativePolicy != nil {
		if task.RepairOnly || task.Skill != nil || task.Output != nil && task.Output.RepairAttempts > 0 || task.Definition != nil && actionHash(task.Definition) != actionHash(w.Definition) {
			return WorkerMessage{}, fmt.Errorf("%w: original native read-only task binding changed", ErrActionIntegrity)
		}
	}
	_, _, secrets, err := m.Factory(ctx, run, w.Role, w.Tools)
	if err != nil {
		return WorkerMessage{}, err
	}
	secrets = m.taskRedactions(run, secrets)
	containsSecret, err := containsCredential([]any{prompt, task.Input, task.Output}, secrets)
	if err != nil {
		return WorkerMessage{}, err
	}
	if containsSecret {
		return WorkerMessage{}, fmt.Errorf("mailbox prompts must use credential references, not secret values")
	}
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkerMessage{}, err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return WorkerMessage{}, fmt.Errorf("%w: %v", ErrActionIntegrity, err)
	}
	var old []byte
	err = tx.QueryRowContext(ctx, "SELECT record FROM messages WHERE worker_id=? AND request_id=?", id, requestID).Scan(&old)
	if err == nil {
		var msg WorkerMessage
		if err = decodeJSONWithNumbers(old, &msg); err != nil {
			return msg, err
		}
		if msg.Prompt != prompt || actionHash([]any{msg.Input, msg.Output, msg.Model, msg.RepairOnly}) != actionHash([]any{task.Input, task.Output, task.Model, task.RepairOnly}) {
			return msg, fmt.Errorf("request_id reused with different content")
		}
		return msg, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return WorkerMessage{}, err
	}
	var workerRecord []byte
	if err = tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=?", id, run).Scan(&workerRecord); err != nil {
		return WorkerMessage{}, err
	}
	if err = decodeJSONWithNumbers(workerRecord, &w); err != nil {
		return WorkerMessage{}, err
	}
	if err = checkNativeHandleWorkerAdmission(ctx, tx, id); err != nil {
		return WorkerMessage{}, err
	}
	if err = w.validateSkillContinuation(); err != nil {
		return WorkerMessage{}, err
	}
	if w.Status != RunStatusRunning {
		if err = managedWorkerHold(ctx, tx, w.ID); err != nil {
			return WorkerMessage{}, err
		}
	}
	if err = checkEffectAdmission(ctx, tx, run); err != nil {
		return WorkerMessage{}, err
	}
	var allowed int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM runs r JOIN executions e ON e.run_id=r.id AND e.generation=r.generation WHERE r.id=? AND r.status='running' AND e.finalizing=0`, run).Scan(&allowed); err != nil {
		return WorkerMessage{}, err
	}
	if allowed != 1 {
		return WorkerMessage{}, fmt.Errorf("originating execution is finalizing or inactive")
	}
	var status string
	if err = tx.QueryRowContext(ctx, "SELECT status FROM workers WHERE id=? AND run_id=?", id, run).Scan(&status); err != nil {
		return WorkerMessage{}, err
	}
	if status == "closed" {
		return WorkerMessage{}, fmt.Errorf("worker is closed")
	}
	var queued, sequence int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE worker_id=? AND status='queued'", id).Scan(&queued); err != nil {
		return WorkerMessage{}, err
	}
	queueLimit := w.MaxQueued
	if queueLimit == 0 {
		queueLimit = m.Limits.MaxQueued
	}
	if queued >= queueLimit {
		return WorkerMessage{}, fmt.Errorf("mailbox limit exhausted")
	}
	if err = tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0)+1 FROM messages WHERE worker_id=?", id).Scan(&sequence); err != nil {
		return WorkerMessage{}, err
	}
	msg := WorkerMessage{TaskAttemptID: task.InvocationID, Input: task.Input, Output: task.Output, Model: task.Model, RepairOnly: task.RepairOnly, ID: randomID(), WorkerID: id, RequestID: requestID, Sequence: sequence, Status: RunStatusQueued, Prompt: prompt, EnqueuedAt: time.Now().UTC()}
	b, _ := json.Marshal(msg)
	if _, err = tx.ExecContext(ctx, "INSERT INTO messages VALUES(?,?,?,?,?,?)", msg.ID, id, requestID, sequence, msg.Status, b); err != nil {
		return msg, err
	}
	if err = addEvent(ctx, tx, run, "worker.message_enqueued", map[string]any{"worker_id": id, "message_id": msg.ID, "sequence": sequence}); err != nil {
		return msg, err
	}
	if err = tx.Commit(); err != nil {
		return msg, err
	}
	m.notify()
	return msg, nil
}
func (m *WorkerManager) Messages(ctx context.Context, run, id string) ([]WorkerMessage, error) {
	if _, err := m.Get(ctx, run, id); err != nil {
		return nil, err
	}
	rows, err := m.Store.db.QueryContext(ctx, "SELECT record FROM messages WHERE worker_id=? ORDER BY sequence", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkerMessage{}
	for rows.Next() {
		var b []byte
		var msg WorkerMessage
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		if err = decodeJSONWithNumbers(b, &msg); err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}
func (m *WorkerManager) Serve(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	defer func() {
		m.mu.Lock()
		for _, cancel := range m.active {
			cancel()
		}
		m.mu.Unlock()
		m.wg.Wait()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// One shared repair sweep covers missed/coalesced mailbox notifications.
			m.notifyWaiters()
		case <-m.wake:
		}
		if m.Store.CheckCleanupPrerequisites(ctx) != nil {
			continue
		}
		if m.AdmissionReady != nil && m.AdmissionReady(ctx) != nil {
			continue
		}
		workers, err := m.eligible(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Error("worker scheduler query failed", "failure_class", "storage")
			continue
		}
		recoveries, recoveryErr := m.managedCodexCandidates(ctx)
		if recoveryErr != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Error("managed original recovery query failed", "failure_class", "storage")
			continue
		}
		recoveryWorkers := map[string]bool{}
		for _, candidate := range recoveries {
			workers = append(workers, candidate.worker)
			recoveryWorkers[candidate.worker.ID] = true
		}
		for _, w := range workers {
			recovering := recoveryWorkers[w.ID]
			if w.Status != "idle" && !recovering {
				continue
			}
			m.mu.Lock()
			_, active := m.active[w.ID]
			if active {
				m.mu.Unlock()
				continue
			}
			current, err := m.Get(ctx, w.RunID, w.ID)
			if err != nil || (!recovering && current.Status != "idle") || (recovering && current.Status != RunStatusNeedsAttention) {
				m.mu.Unlock()
				continue
			}
			lease, available := m.Capacity.TryAcquire()
			if !available {
				m.mu.Unlock()
				goto batchDone
			}
			duration := w.TurnDuration
			if duration <= 0 {
				duration = m.Limits.TurnDuration
			}
			var turnCtx context.Context
			var cancel context.CancelFunc
			if recovering {
				candidate, recoveryErr := m.admitManagedCodexRecovery(ctx, w)
				if recoveryErr != nil {
					lease.Release()
					m.mu.Unlock()
					continue
				}
				w = candidate.worker
				turnCtx, cancel = context.WithDeadline(ctx, managedOriginalDeadline(w, candidate.message))
				turnCtx = context.WithValue(turnCtx, managedCodexResumeKey{}, managedCodexResumeContext{message: candidate.message, recovery: candidate.recovery, sdk: candidate.sdk})
				if candidate.recovery != nil {
					turnCtx = context.WithValue(turnCtx, managedCodexRecoveryKey{}, managedCodexRecoveryContext{value: *candidate.recovery})
				}
			} else {
				turnCtx, cancel = context.WithTimeout(ctx, duration)
			}
			m.active[w.ID] = cancel
			m.activeRuns[w.ID] = w.RunID
			m.done[w.ID] = make(chan struct{})
			m.wg.Add(1)
			m.mu.Unlock()
			go func(w Worker) {
				defer m.wg.Done()
				defer lease.Release()
				defer cancel()
				defer func() {
					m.mu.Lock()
					delete(m.active, w.ID)
					delete(m.activeRuns, w.ID)
					close(m.done[w.ID])
					delete(m.done, w.ID)
					m.mu.Unlock()
					m.notify()
				}()
				m.turn(turnCtx, w, lease)
			}(w)
		}
	batchDone:
	}
}
func (m *WorkerManager) turn(ctx context.Context, w Worker, lease *CapacityLease) {
	defer m.notifyWaiters()
	ctx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	var progressErr error
	var msg WorkerMessage
	var raw []byte
	resume, recovering := ctx.Value(managedCodexResumeKey{}).(managedCodexResumeContext)
	var err error
	if recovering {
		msg = resume.message
	} else {
		err = m.Store.db.QueryRowContext(ctx, "SELECT record FROM messages WHERE worker_id=? AND status='queued' ORDER BY sequence LIMIT 1", w.ID).Scan(&raw)
		if err != nil {
			return
		}
		if err = decodeJSONWithNumbers(raw, &msg); err != nil {
			return
		}
	}
	origin, _, err := m.Store.Load(ctx, w.RunID)
	if err != nil || origin.Status != RunStatusRunning {
		return
	}
	msg.Generation = origin.Generation
	// Provider progress and terminal publication share the original execution
	// owner even for legacy workers without a native definition.
	ctx = fenceContext(ctx, origin)
	admissionStatus := w.Status
	runner, _, secrets, err := m.Factory(ctx, w.RunID, w.Role, w.Tools)
	secrets = m.taskRedactions(w.RunID, secrets)
	if err == nil && w.Access.Workspace != "" {
		runner, err = scopeWorker(runner, w.Role, w.Access.Workspace)
	}
	if err == nil {
		// Only a freshly joined saved terminal may validate its original SDK
		// controls without admitting another turn through the current runtime.
		var retained bool
		if recovering {
			retained, err = m.validateRetainedSDKRecovery(ctx, w, msg, resume.sdk, runner)
		}
		if err == nil && !retained {
			err = validateWorkerNativePolicy(w, runner)
		}
	}
	w.FailureAcknowledgement = nil
	if err != nil {
		w.Status = RunStatusNeedsAttention
		w.Error = Redact(err.Error(), secrets)
		w.FailureClass = classifyFailure(err)
		w.FailureGeneration = origin.Generation
		_ = m.saveWorkerOwned(context.WithoutCancel(ctx), w, admissionStatus)
		return
	}
	var tx *sql.Tx
	var b []byte
	validatedPolicyBinding := actionHash([]any{w.Definition, w.Tools, w.ToolGrants, w.Skill})
	if !recovering {
		tx, err = m.Store.db.BeginTx(ctx, nil)
		if err != nil {
			return
		}
		err = tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND status='idle'", w.ID).Scan(&b)
		if err != nil {
			_ = tx.Rollback()
			return
		}
		if err = decodeJSONWithNumbers(b, &w); err != nil {
			_ = tx.Rollback()
			return
		}
		if actionHash([]any{w.Definition, w.Tools, w.ToolGrants, w.Skill}) != validatedPolicyBinding {
			_ = tx.Rollback()
			return
		}
		if err = w.validateSkillContinuation(); err != nil {
			_ = tx.Rollback()
			w.Status = RunStatusNeedsAttention
			w.Error = err.Error()
			_ = m.saveWorkerOwned(context.WithoutCancel(ctx), w, admissionStatus)
			return
		}
		if err = managedWorkerHold(ctx, tx, w.ID); err != nil {
			_ = tx.Rollback()
			w.Status = RunStatusNeedsAttention
			w.Error = err.Error()
			_ = m.saveWorkerOwned(context.WithoutCancel(ctx), w, admissionStatus)
			return
		}
		if w.Remaining <= 0 {
			_ = tx.Rollback()
			w.Status = RunStatusNeedsAttention
			w.FailureAcknowledgement = nil
			w.Error = "worker turn budget exhausted"
			_ = m.saveWorkerOwned(context.WithoutCancel(ctx), w, admissionStatus)
			return
		}
		if err = checkFence(ctx, tx); err != nil {
			tx.Rollback()
			return
		}
		if err = checkEffectAdmission(ctx, tx, w.RunID); err != nil {
			tx.Rollback()
			return
		}
		if err = checkNativeHandleWorkerAdmission(ctx, tx, w.ID); err != nil {
			tx.Rollback()
			return
		}
		var runStatus string
		if err = tx.QueryRowContext(ctx, "SELECT r.status FROM runs r JOIN executions e ON e.run_id=r.id AND e.generation=r.generation WHERE r.id=? AND e.finalizing=0", w.RunID).Scan(&runStatus); err != nil || runStatus != RunStatusRunning {
			_ = tx.Rollback()
			return
		}
		w.Remaining--
		if w.Skill != nil {
			w.SkillTurnUncertain = true
			w.SkillActiveMessageID = msg.ID
		}
		w.Status = RunStatusRunning
		msg.Status = RunStatusRunning
		msg.StartedAt = time.Now().UTC()
		msg.QueueTimeMS = msg.StartedAt.Sub(msg.EnqueuedAt).Milliseconds()
		b, _ = json.Marshal(w)
		_, err = tx.ExecContext(ctx, "UPDATE workers SET status=?,record=? WHERE id=?", w.Status, b, w.ID)
		if err == nil {
			b, _ = json.Marshal(msg)
			_, err = tx.ExecContext(ctx, "UPDATE messages SET status=?,record=? WHERE id=? AND status='queued'", msg.Status, b, msg.ID)
		}
		if err == nil {
			err = addEvent(ctx, tx, w.RunID, "worker.turn_admitted", map[string]string{"worker_id": w.ID, "message_id": msg.ID})
		}
		if err != nil {
			_ = tx.Rollback()
			return
		}
		if err = tx.Commit(); err != nil {
			return
		}
	} else {
		current, loadErr := m.Get(ctx, w.RunID, w.ID)
		if loadErr != nil || current.Status != RunStatusRunning || !(resume.recovery != nil && managedAdmissionMatches(resume.recovery, current, msg) || resume.sdk != nil && resume.sdk.Admission != nil && resume.sdk.Admission.BoundarySHA256 == managedBoundaryDigest(current, msg) && resume.sdk.Admission.StartedAt.Equal(msg.StartedAt) && current.Remaining <= resume.sdk.Admission.RemainingCeiling) {
			return
		}
		if actionHash([]any{current.Definition, current.Tools, current.ToolGrants, current.Skill}) != validatedPolicyBinding {
			return
		}
		w = current
	}

	var eventMu sync.Mutex
	callbacksClosed := false
	var journalErr error
	retainJournalError := func(err error) {
		eventMu.Lock()
		defer eventMu.Unlock()
		journalErr = errors.Join(journalErr, err)
	}
	expectedSession := w.SessionID
	if msg.RepairOnly {
		// A repair consumes this worker's admitted turn allowance, but runs in
		// a separate provider context and must not replace its durable session.
		expectedSession = ""
	}
	request := AgentRequest{RunID: w.RunID, Generation: origin.Generation, InvocationID: msg.ID, ParentWorkerID: w.ID, AgentID: w.Role, Workspace: w.TaskWorkspace, SessionOwnerID: w.SessionOwnerID, Prompt: msg.Prompt, Definition: w.Definition, Skill: w.Skill, SkillEvidence: w.SkillEvidence, Input: msg.Input, Output: msg.Output, Model: msg.Model, RepairOnly: msg.RepairOnly}
	if w.Skill != nil {
		root, skillErr := m.Store.SkillAssets(ctx, w.RunID, w.Skill)
		if skillErr != nil {
			runner = &failedSessionRunner{err: skillErr}
		} else {
			request.SkillRoot = root
		}
	}
	usageIdentity := UsageIdentity{TaskAttemptID: msg.TaskAttemptID, ID: msg.ID, RunID: w.RunID, WorkerID: w.ID, Kind: "worker", SessionID: expectedSession}
	if source, ok := runner.(interface {
		UsageProvider(string, string) (string, string)
	}); ok {
		model := msg.Model
		if model == "" && w.Definition != nil && w.Definition.Model != "" {
			model = w.Definition.Model
		}
		usageIdentity.Provider, usageIdentity.Model = source.UsageProvider(w.Role, model)
	}
	usageErr := m.Store.BeginUsage(ctx, usageIdentity)
	if usageErr != nil {
		journalErr = workerPersistenceError(usageErr)
		runner = &failedSessionRunner{err: journalErr}
	}
	request.ObserveUsage = func(update UsageUpdate) error {
		eventMu.Lock()
		defer eventMu.Unlock()
		err := workerPersistenceError(m.Store.ObserveUsage(context.WithoutCancel(ctx), usageIdentity, update))
		if err != nil {
			journalErr = errors.Join(journalErr, err)
		}
		return err
	}
	request.AuthorizeSkillChild = func(permitCtx context.Context, observation SkillChildObservation) error {
		eventMu.Lock()
		defer eventMu.Unlock()
		if callbacksClosed {
			return fmt.Errorf("skill child authorization after original turn ended")
		}
		if secret, err := containsCredential(observation, secrets); err != nil || secret {
			return fmt.Errorf("skill child permit contains credential material")
		}
		err := m.Store.authorizeSkillChild(permitCtx, w.ID, msg.ID, observation)
		if err != nil {
			journalErr = errors.Join(journalErr, err)
		}
		return err
	}
	if m.BindTools != nil {
		binding, bindErr := m.BindTools(ctx, ToolInvocation{RunID: w.RunID, Owner: origin.Owner, Generation: origin.Generation, InvocationID: msg.ID, ParentWorkerID: w.ID, Role: w.Role, Workspace: w.Access.Workspace, Secrets: secrets, Grants: w.ToolGrants})
		if bindErr != nil {
			runner = &failedSessionRunner{err: bindErr}
		} else {
			request.Tools = &InvocationTools{Binding: workerToolBinding{ToolBinding: binding, observe: retainJournalError}, Lease: lease}
		}
	}
	invocationJournal := workerInvocationJournal{Journal: m.Store, observe: retainJournalError}
	ctx = runtimeexec.WithBinding(ctx, runtimeexec.Binding{Journal: invocationJournal, Dir: m.Store.Dir, RunID: w.RunID, Generation: origin.Generation, Owner: origin.Owner, LogicalID: msg.ID, Kind: "worker"})
	ctx = context.WithValue(ctx, managedCodexTerminalKey{}, m.managedTerminalRecorder(w, msg, secrets))
	ctx = context.WithValue(ctx, managedSDKTerminalKey{}, m.sdkTerminalRecorder(w, msg, secrets))
	onProviderEvent := func(event ProviderEvent) {
		eventMu.Lock()
		defer eventMu.Unlock()
		if callbacksClosed {
			return
		}
		if event.SessionID != "" {
			if expectedSession != "" && event.SessionID != expectedSession {
				progressErr = fmt.Errorf("provider changed session identity during a turn")
				cancelTurn()
				return
			}
			expectedSession = event.SessionID
		}

		var skillObservation *SkillObservation
		var childObservation *SkillChildObservation
		var retryObservation *SkillAttemptUncertainty
		if event.Type == "skill_evidence" {
			var observation SkillObservation
			if decodeSkillValue(event.Data, &observation) != nil {
				progressErr = fmt.Errorf("malformed skill observation")
				cancelTurn()
				return
			}
			if expectedSession == "" || observation.SessionID != expectedSession {
				progressErr = fmt.Errorf("skill observation is outside the provider session")
				cancelTurn()
				return
			}
			if secret, err := containsCredential(observation, secrets); err != nil || secret {
				progressErr = fmt.Errorf("skill evidence contains credential material")
				cancelTurn()
				return
			}
			skillObservation = &observation
		}
		if event.Type == "skill_child_evidence" {
			var observation SkillChildObservation
			if decodeSkillValue(event.Data, &observation) != nil || expectedSession == "" || observation.SessionID != expectedSession {
				progressErr = fmt.Errorf("malformed or foreign skill child observation")
				cancelTurn()
				return
			}
			if secret, err := containsCredential(observation, secrets); err != nil || secret {
				progressErr = fmt.Errorf("skill child evidence contains credential material")
				cancelTurn()
				return
			}
			childObservation = &observation
		}
		if event.Type == "skill_attempt_uncertainty" {
			var observation SkillAttemptUncertainty
			if decodeSkillValue(event.Data, &observation) != nil || expectedSession == "" || observation.SessionID != expectedSession {
				progressErr = fmt.Errorf("malformed or foreign native retry observation")
				cancelTurn()
				return
			}
			if secret, err := containsCredential(observation, secrets); err != nil || secret {
				progressErr = fmt.Errorf("native retry evidence contains credential material")
				cancelTurn()
				return
			}
			retryObservation = &observation
		}
		event.Data, _ = redactValue(event.Data, secrets).(map[string]any)
		eventCtx := context.WithoutCancel(ctx)
		tx, err := m.Store.db.BeginTx(eventCtx, nil)
		if err != nil {
			progressErr = workerPersistenceError(err)
			cancelTurn()
			return
		}
		defer tx.Rollback()
		if err = checkFence(eventCtx, tx); err != nil {
			progressErr = fmt.Errorf("%w: %v", ErrActionIntegrity, err)
			cancelTurn()
			return
		}
		var b []byte
		var current Worker
		if err = tx.QueryRowContext(eventCtx, "SELECT record FROM workers WHERE id=?", w.ID).Scan(&b); err == nil {
			err = decodeJSONWithNumbers(b, &current)
		}
		if err == nil && skillObservation != nil {
			if current.SkillEvidence == nil {
				current.SkillEvidence = &SkillEvidence{}
			}
			err = current.SkillEvidence.Observe(current.Skill, *skillObservation)
		}
		if err == nil && childObservation != nil {
			if current.SkillEvidence == nil {
				err = fmt.Errorf("skill child event precedes original skill evidence")
			} else {
				err = current.SkillEvidence.ObserveChild(current.Skill, *childObservation)
			}
		}
		if err == nil && childObservation != nil {
			err = retainSkillChildPartialUsageTx(eventCtx, tx, usageIdentity, current)
		}
		if err == nil && retryObservation != nil {
			if current.SkillEvidence == nil {
				current.SkillEvidence = &SkillEvidence{}
			}
			err = current.SkillEvidence.ObserveUncertainAttempt(current.Skill, *retryObservation)
		}
		if err == nil && (event.SessionID != "" || skillObservation != nil || childObservation != nil || retryObservation != nil) {
			if event.SessionID != "" && !msg.RepairOnly {
				current.SessionID = event.SessionID
				w.SessionID = event.SessionID
			}
			w.SkillEvidence = current.SkillEvidence
			b, _ = json.Marshal(current)
			_, err = tx.ExecContext(eventCtx, "UPDATE workers SET record=? WHERE id=?", b, w.ID)
		}
		if err == nil {
			err = addEvent(eventCtx, tx, w.RunID, "worker.progress", map[string]any{"worker_id": w.ID, "event": event})
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			progressErr = workerPersistenceError(err)
			cancelTurn()
		}

	}
	var result SessionResult
	var turnErr error
	if recovering && resume.sdk != nil && resume.sdk.State == "terminal" && resume.sdk.Terminal != nil {
		result = *resume.sdk.Terminal
	} else if recovering && resume.recovery != nil && resume.recovery.State == "terminal" && resume.recovery.Terminal != nil {
		result = *resume.recovery.Terminal
	} else {
		result, turnErr = runner.RunTurn(ctx, SessionRequest{AgentRequest: request, SessionID: expectedSession}, onProviderEvent)
	}
	eventMu.Lock()
	callbacksClosed = true
	retainedJournalErr := journalErr
	eventMu.Unlock()
	turnErr = errors.Join(turnErr, retainedJournalErr)
	if w.Skill != nil && turnErr == nil {
		turnErr = w.SkillEvidence.Complete(w.Skill)
	}
	retained, retainErr := m.retainManagedCodexProcessLoss(ctx, w, msg, turnErr)
	if retainErr != nil {
		turnErr = errors.Join(turnErr, retainErr)
	}
	if retained {
		return
	}
	// Failed admission never starts the provider. In particular, cancellation
	// can leave no usage row, so final accounting would invent a storage failure.
	managedTerminal := false
	managedAdmission := false
	var checkpointErr error
	if usageIdentity.Provider == "codex-app-server" {
		managedTerminal, checkpointErr = managedCheckpointExists(context.WithoutCancel(ctx), m.Store, msg.ID)
		var admissionErr error
		managedAdmission, admissionErr = managedCodexAdmissionPresent(context.WithoutCancel(ctx), m.Store, msg.ID)
		checkpointErr = errors.Join(checkpointErr, admissionErr)
	}
	if checkpointErr != nil {
		turnErr = errors.Join(turnErr, checkpointErr)
	}
	if usageIdentity.Provider == "codex-app-server" && turnErr != nil && !managedTerminal {
		if holdErr := holdManagedCodexAdmission(context.WithoutCancel(ctx), w.RunID, msg.ID); holdErr != nil {
			turnErr = errors.Join(turnErr, holdErr)
		}
	}
	var sdkAttempt int
	if usageIdentity.Provider == "claude-sdk" {
		if e := m.Store.db.QueryRowContext(context.WithoutCancel(ctx), `SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key=?`, msg.ID, managedSDKAttemptKey).Scan(&sdkAttempt); e != nil {
			turnErr = errors.Join(turnErr, workerPersistenceError(e))
		}
	}
	if usageErr == nil && !managedTerminal && sdkAttempt == 0 {
		update := usageUpdate(result.Outputs, true)
		if (w.Skill != nil || sdkAttempt != 0) && (turnErr != nil || progressErr != nil || ctx.Err() != nil) {
			update.Incomplete = true
		}
		if update.SessionID == "" {
			update.SessionID = result.SessionID
		}
		if err := m.Store.ObserveUsage(context.WithoutCancel(ctx), usageIdentity, update); err != nil {
			turnErr = errors.Join(turnErr, workerPersistenceError(err))
		}
	}
	// Retain admission evidence before validation replaces the diagnostic.
	failureCauses := errors.Join(turnErr, progressErr)
	if progressErr != nil {
		turnErr = progressErr
	}
	if result.SessionID != "" {
		if expectedSession != "" && result.SessionID != expectedSession {
			turnErr = fmt.Errorf("provider returned an unexpected resumed session identity")
		} else if !msg.RepairOnly {
			w.SessionID = result.SessionID
		}
	}
	// Settlement compares the exact redacted provider evidence, before the
	// controller adds its public policy receipt or removes untrusted output.
	providerResult := result
	if sdkAttempt != 0 || managedTerminal {
		providerResult.Outputs, _ = redactValue(result.Outputs, secrets).(map[string]any)
		if result.TaskPolicy != nil {
			policy := *result.TaskPolicy
			policy.Grant.NativeTools = append([]string(nil), result.TaskPolicy.Grant.NativeTools...)
			providerResult.TaskPolicy = &policy
		}
	}
	if result.TaskEffort != nil {
		evidence := *result.TaskEffort
		result.TaskEffort = &evidence
	}
	effortErr := retainNativeTaskEffort(w, msg, &result, turnErr == nil)
	if effortErr != nil {
		turnErr = errors.Join(turnErr, effortErr)
	}
	policyErr := retainNativeTaskPolicy(w, msg, &result, turnErr == nil)
	if policyErr != nil {
		turnErr = errors.Join(turnErr, policyErr)
	}
	result.Outputs, _ = redactValue(result.Outputs, secrets).(map[string]any)
	encoded, _ := json.Marshal(result)
	outputLimit := w.MaxOutput
	if outputLimit == 0 {
		outputLimit = m.Limits.MaxOutput
	}
	if len(encoded) > outputLimit {
		// Discard provider outputs, retaining the validated controller receipt
		// alongside its typed binding. Frozen waits must still verify both.
		publicPolicy := result.Outputs["tool_policy"]
		result.Outputs = nil
		if result.TaskPolicy != nil && publicPolicy != nil {
			result.Outputs = map[string]any{"tool_policy": publicPolicy}
		}
		// Grant validation runs after the original failure causes are captured.
		// Its integrity error must survive replacement of the size diagnostic.
		turnErr = errors.Join(policyErr, effortErr, fmt.Errorf("worker output exceeds limit"))
	}
	msg.Result = result
	msg.FailureClass = classifyFailure(turnErr)
	msg.UnsafeFailureClass = unsafeWorkerFailureClass(errors.Join(failureCauses, turnErr))
	if (sdkAttempt != 0 || managedAdmission) && (turnErr != nil || ctx.Err() != nil || result.Status != RunStatusSucceeded) {
		msg.UnsafeFailureClass = "integrity"
	}
	msg.FinishedAt = time.Now().UTC()
	msg.Status = RunStatusSucceeded
	if turnErr != nil || result.Status != RunStatusSucceeded {
		msg.Status = RunStatusFailed
		msg.Error = Redact(fmt.Sprint(turnErr), secrets)
	}
	if ctx.Err() != nil && (w.Definition == nil || turnErr == nil || cancellationOnly(turnErr) || onlyError(turnErr, context.DeadlineExceeded)) {
		msg.Status = "interrupted"
		msg.Error = ctx.Err().Error()
	}
	w.Status = "idle"
	w.Error = msg.Error
	tx, err = m.Store.db.BeginTx(context.Background(), nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err = checkFence(context.WithoutCancel(ctx), tx); err != nil {
		return
	}
	var current Worker
	if err = tx.QueryRow("SELECT record FROM workers WHERE id=?", w.ID).Scan(&b); err != nil {
		return
	}
	if err = decodeJSONWithNumbers(b, &current); err != nil {
		return
	}
	current.SessionID = w.SessionID
	if current.Skill != nil && msg.Status == RunStatusSucceeded {
		if err = completeSkillChildTx(context.WithoutCancel(ctx), tx, current, msg.ID); err != nil {
			// Accounting can retain a known usage floor while rejecting the
			// provider's terminal aggregate. Persist that failed completion under
			// this fence, retaining the original effects hold and child permit.
			turnErr = fmt.Errorf("native skill completion rejected: %w", err)
			msg.Status = RunStatusFailed
			msg.Error = Redact(turnErr.Error(), secrets)
			msg.FailureClass = classifyFailure(turnErr)
			msg.UnsafeFailureClass = unsafeWorkerFailureClass(errors.Join(failureCauses, turnErr))
			w.Error = msg.Error
		} else {
			current.SkillTurnUncertain = false
			current.SkillActiveMessageID = ""
		}
	}
	current.Error = w.Error
	current.FailureClass = msg.FailureClass
	current.FailureAcknowledgement = nil
	current.FailureGeneration = msg.Generation
	if current.Status != "closed" {
		current.Status = "idle"
		if progressErr != nil || errors.Is(turnErr, process.ErrCleanup) || (turnErr != nil && ctx.Err() == nil) || (managedAdmission && turnErr != nil) || ((sdkAttempt != 0 || managedAdmission) && msg.Status != RunStatusSucceeded) {
			current.Status = RunStatusNeedsAttention
		}
	}
	if sdkAttempt != 0 && msg.Status == RunStatusSucceeded {
		if err = settleManagedSDKAttempt(context.WithoutCancel(ctx), tx, current, msg, providerResult); err != nil {
			return
		}
	}
	w = current
	b, _ = json.Marshal(w)
	if _, err = tx.Exec("UPDATE workers SET status=?,record=? WHERE id=?", w.Status, b, w.ID); err != nil {
		return
	}
	if managedTerminal {
		if msg.Status != RunStatusSucceeded || turnErr != nil {
			return
		}
		if err = finishManagedCodexCheckpoint(context.WithoutCancel(ctx), tx, usageIdentity, providerResult); err != nil {
			return
		}
	}
	b, _ = json.Marshal(msg)
	if _, err = tx.Exec("UPDATE messages SET status=?,record=? WHERE id=?", msg.Status, b, msg.ID); err != nil {
		return
	}
	if err = addEvent(context.Background(), tx, w.RunID, "worker.turn_completed", msg); err != nil {
		return
	}
	_ = tx.Commit()
}
func (m *WorkerManager) Interrupt(ctx context.Context, run, id string, closeWorker bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Execution cancellation must work even when storage is unavailable.
	if m.activeRuns[id] == run {
		if cancel := m.active[id]; cancel != nil {
			cancel()
		}
	}
	if !closeWorker {
		_, err := m.Get(ctx, run, id)
		return err
	}
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return err
	}
	var raw []byte
	var worker Worker
	if err = tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=?", id, run).Scan(&raw); err != nil {
		return err
	}
	if err = decodeJSONWithNumbers(raw, &worker); err != nil {
		return err
	}
	worker.Status = "closed"
	raw, err = json.Marshal(worker)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE workers SET status='closed',record=? WHERE id=?", raw, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	m.notifyWaiters()

	return nil
}
func (m *WorkerManager) CancelRun(ctx context.Context, run string) error {
	m.mu.Lock()
	for id, origin := range m.activeRuns {
		if origin == run {
			m.active[id]()
		}
	}
	m.mu.Unlock()
	workers, err := m.List(ctx, run)
	if err != nil {
		return err
	}
	for _, w := range workers {
		if err = m.Interrupt(ctx, run, w.ID, true); err != nil {
			return err
		}
	}
	return nil
}

func (m *WorkerManager) Resume(ctx context.Context, run, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, active := m.active[id]; active {
		return fmt.Errorf("worker is active")
	}
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkNativeHandleWorkerAdmission(ctx, tx, id); err != nil {
		return err
	}
	var w Worker
	var raw []byte
	if err = tx.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=? AND run_id=?", id, run).Scan(&raw); err != nil {
		return err
	}
	if err = decodeJSONWithNumbers(raw, &w); err != nil {
		return err
	}
	if w.Status != RunStatusNeedsAttention {
		return fmt.Errorf("worker does not need recovery")
	}
	if err = w.validateSkillContinuation(); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT record FROM messages WHERE worker_id=?", id)
	if err != nil {
		return err
	}
	var messages []WorkerMessage
	for rows.Next() {
		var message WorkerMessage
		if err = rows.Scan(&raw); err == nil {
			err = decodeJSONWithNumbers(raw, &message)
		}
		if err != nil {
			rows.Close()
			return err
		}
		messages = append(messages, message)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if err = managedWorkerHold(ctx, tx, w.ID); err != nil {
		return err
	}
	if err = checkEffectAdmission(ctx, tx, run); err != nil {
		return err
	}
	var allowed int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM runs r JOIN executions e ON e.run_id=r.id AND e.generation=r.generation WHERE r.id=? AND r.status='running' AND e.finalizing=0`, run).Scan(&allowed); err != nil {
		return err
	}
	if allowed != 1 {
		return fmt.Errorf("originating execution is finalizing or inactive")
	}

	for _, msg := range messages {
		if msg.Status == RunStatusRunning {
			msg.Status = "interrupted"
			msg.Error = "owner stopped; explicitly acknowledged without replaying this turn"
			b, _ := json.Marshal(msg)
			if _, err = tx.ExecContext(ctx, "UPDATE messages SET status=?,record=? WHERE id=?", msg.Status, b, msg.ID); err != nil {
				return err
			}
		}
	}
	w.Status = "idle"
	w.Error = ""
	w.FailureClass = ""
	b, _ := json.Marshal(w)
	if _, err = tx.ExecContext(ctx, "UPDATE workers SET status=?,record=? WHERE id=?", w.Status, b, w.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// EffectiveWorkerTurnCeiling applies the same role cap as Spawn to an initialized
// manager's turn ceiling. Callers describing the standard engine use
// DefaultWorkerLimits; custom manager policies must supply their actual ceiling.
func EffectiveWorkerTurnCeiling(managerCeiling, roleCeiling int) int {
	return capWorkerLimits(WorkerLimits{MaxTurns: managerCeiling}, WorkerLimits{MaxTurns: roleCeiling}).MaxTurns
}

// ResolveWorkerTurns applies the worker's default and effective turn ceiling.
func ResolveWorkerTurns(turns, ceiling int) (int, error) {
	if turns == 0 {
		turns = ceiling
	}
	if turns < 1 || turns > ceiling {
		return 0, fmt.Errorf("worker turn budget exceeds policy")
	}
	return turns, nil
}

func capWorkerLimits(parent, child WorkerLimits) WorkerLimits {
	min := func(a, b int) int {
		if b > 0 && b < a {
			return b
		}
		return a
	}
	parent.MaxWorkers = min(parent.MaxWorkers, child.MaxWorkers)
	parent.MaxDepth = min(parent.MaxDepth, child.MaxDepth)
	parent.MaxQueued = min(parent.MaxQueued, child.MaxQueued)
	parent.MaxTurns = min(parent.MaxTurns, child.MaxTurns)
	parent.MaxOutput = min(parent.MaxOutput, child.MaxOutput)
	if child.TurnDuration > 0 && child.TurnDuration < parent.TurnDuration {
		parent.TurnDuration = child.TurnDuration
	}
	return parent
}
