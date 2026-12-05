// Package controller owns durable workflow admission independently of clients.
package controller

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/operational"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type StartRequest struct {
	Dispatcher *plugins.DispatchIntent `json:"dispatcher,omitempty"`
	Package    *PackageRequest         `json:"package,omitempty"`
	TaskGroup  string                  `json:"task_group,omitempty"`
	RequestID  string                  `json:"request_id,omitempty"`
	Ref        string                  `json:"ref"`
	Inputs     map[string]any          `json:"inputs,omitempty"`
	SecretRefs map[string]string       `json:"secret_refs,omitempty"`
}

// PackageRequest selects a local immutable package, never execution authority.
// The controller captures and hashes its own validated bytes before deduplication.
type PackageRequest struct {
	Root  string `json:"root"`
	Skill string `json:"skill"`
}
type Server struct {
	// RecoveryOnly bootstraps operational settings from a retained run. Those
	// settings never authorize new admissions; restart normally to launch work.
	RecoveryOnly       bool
	Operational        operational.Config
	Logger             *slog.Logger
	schedulerHeartbeat atomic.Int64
	storageErrors      atomic.Int64
	MaxQueued          int
	Workers            *workflows.WorkerManager
	Executor           *workflows.Executor
	Store              *workflows.SQLiteStore
	Dir                string
	MaxRuns            int
	RunTimeout         time.Duration
	mu                 sync.Mutex
	active             map[string]context.CancelFunc
	canceled           map[string]bool
	ctx                context.Context
	wake               chan struct{}
	wg                 sync.WaitGroup
	stop               context.CancelFunc
}

func ResolveSecrets(refs map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for key, env := range refs {
		if env == "" {
			return nil, fmt.Errorf("secret %s has empty environment reference", key)
		}
		v, ok := os.LookupEnv(env)
		if !ok {
			return nil, fmt.Errorf("credential reference %q is unavailable in controller environment", env)
		}
		out[key] = v
	}
	return out, nil
}
func (s *Server) Serve(ctx context.Context) error {
	ctx, stopOwner := context.WithCancel(ctx)
	defer stopOwner()
	startupLogger := s.Logger
	if startupLogger == nil {
		startupLogger = slog.Default()
	}
	startupStarted := time.Now()
	startupLogger.Info("controller startup phase", "phase", "own_workspace", "event", "start")
	lock, err := Own(s.Dir)
	if err != nil {
		startupLogger.Info("controller startup phase", "phase", "own_workspace", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	startupLogger.Info("controller startup phase", "phase", "own_workspace", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "ok")
	defer lock.Close()
	startupStarted = time.Now()
	startupLogger.Info("controller startup phase", "phase", "migrate_state", "event", "start")
	if err = s.Store.Migrate(ctx, lock); err != nil {
		startupLogger.Info("controller startup phase", "phase", "migrate_state", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	startupLogger.Info("controller startup phase", "phase", "migrate_state", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "ok")
	startupStarted = time.Now()
	startupLogger.Info("controller startup phase", "phase", "configure_native_plan_verification", "event", "start")
	if err = s.Executor.ConfigureNativePlanVerification(); err != nil {
		startupLogger.Info("controller startup phase", "phase", "configure_native_plan_verification", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	startupLogger.Info("controller startup phase", "phase", "configure_native_plan_verification", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "ok")
	startupStarted = time.Now()
	startupLogger.Info("controller startup phase", "phase", "validate_dispatcher_admissions", "event", "start")
	if err = s.validateDispatcherAdmissions(ctx); err != nil {
		startupLogger.Info("controller startup phase", "phase", "validate_dispatcher_admissions", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	startupLogger.Info("controller startup phase", "phase", "validate_dispatcher_admissions", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "ok")
	startupStarted = time.Now()
	startupLogger.Info("controller startup phase", "phase", "recover_retained_state", "event", "start")
	if err = s.Store.Recover(ctx); err != nil {
		startupLogger.Info("controller startup phase", "phase", "recover_retained_state", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	startupLogger.Info("controller startup phase", "phase", "recover_retained_state", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "ok")
	s.ctx = ctx
	s.stop = stopOwner
	s.active = map[string]context.CancelFunc{}
	s.canceled = map[string]bool{}
	s.wake = make(chan struct{}, 1)
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	s.schedulerHeartbeat.Store(time.Now().UnixNano())
	s.Executor.Ready = s.requireReady
	reconciliationDone := make(chan struct{})
	go func() {
		defer close(reconciliationDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			probe, cancel := context.WithTimeout(ctx, 15*time.Second)
			wasPending := s.Store.CheckCleanupPrerequisites(probe) != nil
			if err := s.Store.ReconcileInvocations(probe, ""); err != nil {
				s.Logger.Error("invocation reconciliation remains uncertain", "failure_class", "cleanup")
			}
			if wasPending && s.Store.CheckCleanupPrerequisites(probe) == nil {
				s.Logger.Info("cleanup reconciliation restored admission prerequisites")
			}
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	defer func() { stopOwner(); <-reconciliationDone }()
	if s.MaxQueued <= 0 {
		s.MaxQueued = 128
	}
	if s.RunTimeout <= 0 {
		s.RunTimeout = 30 * time.Minute
	}
	if s.MaxRuns <= 0 {
		s.MaxRuns = 4
	}
	if s.Executor.Capacity != nil {
		if s.Executor.Slots == nil {
			s.Executor.Slots = s.Executor.Capacity.Slots
		} else if s.Executor.Slots != s.Executor.Capacity.Slots {
			return fmt.Errorf("controller capacity and compatibility slots must share one boundary")
		}
	}
	if s.Executor.Slots == nil {
		limit := s.Executor.MaxParallel
		if limit <= 0 {
			limit = 4
		}
		s.Executor.Slots = make(chan struct{}, limit)
	}
	if s.Executor.Capacity == nil {
		s.Executor.Capacity = &workflows.Capacity{Slots: s.Executor.Slots}
	}
	s.Executor.BeforeFinalize = func(ctx context.Context, id string) error {
		var workerErr error
		if s.Workers != nil {
			workerErr = s.Workers.StopRun(ctx, id)
		}
		return errors.Join(workerErr, s.Store.CheckToolEffects(ctx, id), s.Store.ReconcileInvocations(ctx, id), s.Store.CheckInvocationCleanup(ctx, id))
	}
	var workerDone chan struct{}
	if s.Workers != nil {
		s.Executor.Workers = s.Workers
		s.Workers.AdmissionReady = s.requireReady
		s.Workers.Slots = s.Executor.Slots
		s.Workers.Capacity = s.Executor.Capacity
		startupStarted = time.Now()
		startupLogger.Info("controller startup phase", "phase", "initialize_workers", "event", "start")
		if err = s.Workers.Init(ctx); err != nil {
			startupLogger.Info("controller startup phase", "phase", "initialize_workers", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
			return err
		}
		startupLogger.Info("controller startup phase", "phase", "initialize_workers", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "ok")
		workerDone = make(chan struct{})
		go func() { defer close(workerDone); s.Workers.Serve(ctx) }()
		defer func() { stopOwner(); <-workerDone }()
	}
	startupStarted = time.Now()
	startupLogger.Info("controller startup phase", "phase", "publish_controller_address", "event", "start")
	socket, cleanSocketDir, err := newSocketAddress(s.Dir)
	if err != nil {
		startupLogger.Info("controller startup phase", "phase", "publish_controller_address", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	defer cleanSocketDir()
	_ = os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		startupLogger.Info("controller startup phase", "phase", "publish_controller_address", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	defer os.Remove(socket)
	if err = os.Chmod(socket, 0600); err != nil {
		_ = listener.Close()
		startupLogger.Info("controller startup phase", "phase", "publish_controller_address", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	if err = writeSocketAddress(s.Dir, socket); err != nil {
		_ = listener.Close()
		startupLogger.Info("controller startup phase", "phase", "publish_controller_address", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "error")
		return err
	}
	startupLogger.Info("controller startup phase", "phase", "publish_controller_address", "event", "complete", "elapsed_ns", time.Since(startupStarted).Nanoseconds(), "outcome", "ok")
	defer os.Remove(filepath.Join(s.Dir, "controller.address"))
	server := &http.Server{Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	loopDone := make(chan struct{})
	go func() { defer close(loopDone); s.loop() }()
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = server.Close()
		case <-stop:
		}
	}()
	err = server.Serve(listener)
	close(stop)
	stopOwner()
	<-loopDone
	s.mu.Lock()
	for _, cancel := range s.active {
		cancel()
	}
	s.mu.Unlock()
	// The owner lock is held until every supervised execution has stopped.
	s.wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
func (s *Server) loop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
		s.schedulerHeartbeat.Store(time.Now().UnixNano())
		if s.Store.CheckCleanupPrerequisites(s.ctx) != nil {
			continue
		}
		if s.requireReady(s.ctx) != nil {
			continue
		}
		if err := s.queueInputContinuations(s.ctx); err != nil {
			s.Logger.Error("input continuation admission deferred", "error", err)
		}
		runs, err := s.Store.Queued(s.ctx)
		if err != nil {
			s.storageErrors.Add(1)
			s.Logger.Error("run scheduler query failed", "failure_class", "storage")
			continue
		}
		// Indexed admission order, bounded independently of terminal history.
		for _, r := range runs {
			if r.Status != workflows.RunStatusQueued {
				continue
			}
			// Admission can retain ownership through slow capture/preparation.
			// Defer scheduling without blocking this loop's next heartbeat.
			if !s.mu.TryLock() {
				break
			}
			_, busy := s.active[r.ID]
			if len(s.active) >= s.MaxRuns {
				s.mu.Unlock()
				break
			}
			if busy {
				s.mu.Unlock()
				continue
			}
			current, _, loadErr := s.Store.Load(s.ctx, r.ID)
			if loadErr != nil || current.Status != workflows.RunStatusQueued {
				s.mu.Unlock()
				continue
			}
			ctx, cancel := context.WithTimeout(s.ctx, s.RunTimeout)
			s.active[r.ID] = cancel
			s.wg.Add(1)
			s.mu.Unlock()
			go s.executeOwner(ctx, cancel, r.ID, current.Generation)
		}
	}
}

// Hold controller ownership through admission so a published wait cannot
// advance its generation until executeOwner has completed all cleanup.
func (s *Server) queueInputContinuations(ctx context.Context) error {
	// Keep the admission/cleanup fence while allowing the scheduler to keep
	// making progress when another owner holds it. Retry on the next tick.
	if !s.mu.TryLock() {
		return nil
	}
	defer s.mu.Unlock()
	active := make([]string, 0, len(s.active))
	for id := range s.active {
		active = append(active, id)
	}
	return s.Store.QueueInputContinuationsExcept(ctx, s.MaxQueued, active...)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.diagnosticAPI(w, r) {
		return
	}
	if s.dispatcherSessionAPI(w, r) {
		return
	}
	knownSecrets := map[string]string{}
	if source, ok := s.Executor.Agents.(interface{ SecretValues() map[string]string }); ok {
		for key, value := range source.SecretValues() {
			knownSecrets[key] = value
		}
	}
	fail := func(code int, err error) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": workflows.Redact(err.Error(), knownSecrets)})
	}
	encode := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/health" && r.Method == "GET" {
		h := sha256.Sum256(s.Executor.Roles)
		encode(map[string]any{"version": 1, "engine_version": buildinfo.Version, "capabilities": workflows.Capabilities(), "build": buildinfo.Metadata(), "roles_hash": hex.EncodeToString(h[:]), "parallel": cap(s.Executor.Slots)})
		return
	}
	if r.URL.Path == "/workflows" && r.Method == "GET" {
		v, err := s.Executor.Discover()
		if err != nil {
			fail(500, err)
			return
		}
		encode(v)
		return
	}
	if r.URL.Path == "/shutdown" && r.Method == "POST" {
		const response = "{\"stopping\":true}\n"
		// Close may run before the handler returns and finishes chunked framing.
		w.Header().Set("Content-Length", strconv.Itoa(len(response)))
		_, _ = w.Write([]byte(response))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		s.stop()
		return
	}
	if r.URL.Path == "/runs" {
		switch r.Method {
		case "GET":
			if r.URL.Query().Has("limit") || r.URL.Query().Has("cursor") {
				limit, err := inspectionLimit(r)
				if err != nil {
					fail(400, err)
					return
				}
				page, err := s.Store.ListPage(r.Context(), limit, r.URL.Query().Get("cursor"))
				if err != nil {
					fail(400, err)
					return
				}
				encode(page)
				return
			}
			v, err := s.Store.List(r.Context())
			if err != nil {
				fail(500, err)
				return
			}
			encode(v)
			return
		case "POST":
			if s.RecoveryOnly {
				fail(409, fmt.Errorf("recovery controller cannot admit fresh work; restart with current workspace configuration"))
				return
			}
			var req StartRequest
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
			d.UseNumber()
			d.DisallowUnknownFields()
			if err := d.Decode(&req); err != nil {
				fail(400, err)
				return
			}

			s.mu.Lock()
			defer s.mu.Unlock()
			var packageSource *workflows.PackageSource
			if req.Dispatcher != nil {
				if req.Package != nil || req.Ref != "" || req.RequestID != "" || req.TaskGroup != "" || len(req.Inputs) != 0 || len(req.SecretRefs) != 0 {
					fail(400, fmt.Errorf("dispatcher admission requires only the typed intent"))
					return
				}
				var err error
				packageSource, err = s.prepareDispatcher(*req.Dispatcher)
				if err != nil {
					fail(400, err)
					return
				}
				i := req.Dispatcher
				req.RequestID, req.Inputs, req.SecretRefs, req.TaskGroup = i.Scope.RequestID, i.Inputs, i.SecretRefs, i.TaskGroup
				req.Ref = packageSource.Binding.Workflow
			} else if req.Package != nil {
				if req.RequestID == "" || req.Package.Root == "" || !filepath.IsAbs(req.Package.Root) || req.Ref != "" {
					fail(400, fmt.Errorf("packaged admission requires request_id, absolute package root and skill, without ref"))
					return
				}
				captured, err := plugins.Capture(req.Package.Root)
				if err == nil {
					packageSource, err = captured.Admission(req.Package.Skill)
				}
				if err != nil {
					fail(400, err)
					return
				}
				if packageSource.Binding.EngineVersion != buildinfo.Version {
					fail(400, fmt.Errorf("package requires exact engine %s; running %s", packageSource.Binding.EngineVersion, buildinfo.Version))
					return
				}
				req.Ref = packageSource.Binding.Workflow
			}
			skillSources, err := s.Executor.CaptureSkillInputs(r.Context(), req.Ref, req.Inputs, packageSource)
			if err != nil {
				fail(400, err)
				return
			}
			if req.RequestID != "" {
				if len(req.RequestID) > 128 {
					fail(400, fmt.Errorf("request_id exceeds 128 bytes"))
					return
				}
				existing, snap, lookupErr := s.Store.AdmissionRequest(r.Context(), req.RequestID)
				if lookupErr == nil {
					ref, _ := workflows.CanonicalLocalRef(req.Ref)
					c, _ := json.Marshal(req.SecretRefs)
					d, _ := json.Marshal(snap.SecretRefs)
					group, _ := snap.Metadata["task_group"].(string)
					var packageBinding *workflows.PackageBinding
					if packageSource != nil {
						packageBinding = &packageSource.Binding
					}
					if !workflows.JSONValuesEqual(workflows.SkillInputIdentities(skillSources), snap.SkillInputs) || !workflows.SamePackage(packageBinding, snap.Package) || existing.WorkflowRef != ref || !workflows.JSONValuesEqual(req.Inputs, snap.Inputs) || string(c) != string(d) || req.TaskGroup != group {
						fail(409, fmt.Errorf("request_id reused with different content"))
						return
					}
					encode(existing)
					return
				}
				if !errors.Is(lookupErr, sql.ErrNoRows) {
					fail(500, lookupErr)
					return
				}
			}
			if err := s.requireReady(r.Context()); err != nil {
				fail(503, err)
				return
			}
			secrets, err := ResolveSecrets(req.SecretRefs)
			for key, value := range secrets {
				knownSecrets[key] = value
			}
			if err != nil {
				fail(400, err)
				return
			}
			queued, err := s.Store.QueueDepth(r.Context())
			if err != nil {
				fail(500, err)
				return
			}
			if queued >= s.MaxQueued {
				fail(429, fmt.Errorf("queued run limit reached"))
				return
			}
			run, err := s.Executor.Prepare(r.Context(), workflows.RunRequest{SkillSources: skillSources, Package: packageSource, TaskGroup: req.TaskGroup, RequestID: req.RequestID, Ref: req.Ref, Inputs: req.Inputs, SecretRefs: req.SecretRefs, Secrets: secrets})
			if err != nil {
				fail(400, err)
				return
			}
			select {
			case s.wake <- struct{}{}:
			default:
			}
			w.WriteHeader(202)
			encode(run)
			return
		}
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "runs" || len(parts[1]) != 32 || strings.Trim(parts[1], "0123456789abcdef") != "" {
		fail(404, fmt.Errorf("unknown endpoint"))
		return
	}
	id := parts[1]
	// Stopping already active work remains possible when its checkpoint cannot
	// be trusted. This fallback never starts or resumes unverified work.
	stopExisting := func() {
		if r.Method == "POST" && len(parts) == 3 && parts[2] == "cancel" {
			s.mu.Lock()
			if cancel := s.active[id]; cancel != nil {
				cancel()
			}
			s.mu.Unlock()
			if s.Workers != nil {
				_ = s.Workers.CancelRun(context.WithoutCancel(r.Context()), id)
			}
		}
		if r.Method == "POST" && len(parts) == 5 && parts[2] == "workers" && (parts[4] == "interrupt" || parts[4] == "close") && s.Workers != nil {
			_ = s.Workers.Interrupt(context.WithoutCancel(r.Context()), id, parts[3], parts[4] == "close")
		}
	}
	if s.Executor != nil {
		if err := s.Executor.VerifyNativePlan(r.Context(), id); err != nil {
			stopExisting()
			if errors.Is(err, sql.ErrNoRows) {
				fail(http.StatusNotFound, err)
			} else {
				http.Error(w, "run verification failed", http.StatusConflict)
			}
			return
		}
	}
	run, snap, err := s.Store.Load(r.Context(), id)
	if err != nil {
		stopExisting()
		code := 500
		if errors.Is(err, sql.ErrNoRows) {
			code = 404
		}
		fail(code, err)
		return
	}
	for _, ref := range snap.SecretRefs {
		if value, ok := os.LookupEnv(ref); ok {
			knownSecrets[ref] = value
		}
	}
	if s.Executor.RoleRunner != nil {
		if runner, err := s.Executor.RoleRunner(snap.Roles); err == nil {
			if source, ok := runner.(interface{ SecretValues() map[string]string }); ok {
				for key, value := range source.SecretValues() {
					knownSecrets[key] = value
				}
			}
		}
	}
	if s.inputAPI(w, r, run, parts) {
		return
	}
	if len(parts) == 2 && r.Method == "GET" {
		owner := run.OriginID
		if owner == "" {
			owner = id
		}
		usage, usageErr := s.Store.Usage(r.Context(), owner)
		if usageErr != nil {
			fail(500, usageErr)
			return
		}
		run.Usage = &usage.Summary
		encode(run)
		return
	}
	if len(parts) >= 3 && parts[2] == "workers" {
		if s.Workers == nil {
			fail(501, fmt.Errorf("live workers are not configured"))
			return
		}
		s.workerAPI(w, r, id, parts[3:], knownSecrets)
		return
	}
	if len(parts) == 4 && parts[2] == "artifacts" && r.Method == "GET" {
		data, err := s.Store.Artifact(r.Context(), id, parts[3])
		if err != nil {
			fail(404, err)
			return
		}
		encode(map[string]string{"id": parts[3], "text": string(data)})
		return
	}
	if len(parts) == 3 && (parts[2] == "cancel" || parts[2] == "resume") {
		if origin, ok := snap.Metadata["origin_run_id"].(string); ok && origin != "" && origin != id {
			fail(409, fmt.Errorf("control the originating run %s", origin))
			return
		}
	}
	if len(parts) == 3 {
		switch parts[2] {
		case "artifacts":
			if r.Method == "GET" {
				v, err := s.Store.Artifacts(r.Context(), id)
				if err != nil {
					fail(500, err)
					return
				}
				encode(v)
				return
			}
		case "events":
			if r.Method == "GET" {
				after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
				v, err := s.Store.Events(r.Context(), id, after)
				if err != nil {
					fail(500, err)
					return
				}
				encode(v)
				return
			}
		case "attempts":
			if r.Method == "GET" {
				v, err := s.Store.Attempts(r.Context(), id)
				if err != nil {
					fail(500, err)
					return
				}
				encode(v)
				return
			}
		case "tool-calls":
			if r.Method == "GET" {
				records, err := s.Store.ToolCalls(r.Context(), id, r.URL.Query().Get("all") != "true")
				if err != nil {
					fail(500, err)
					return
				}
				encode(records)
				return
			}
		case "usage":
			if r.Method == "GET" {
				usage, err := s.Store.Usage(r.Context(), id)
				if err != nil {
					fail(500, err)
					return
				}
				encode(usage)
				return
			}
		case "invocations":
			if r.Method == "GET" {
				records, err := s.Store.Invocations(r.Context(), id, r.URL.Query().Get("all") != "true")
				if err != nil {
					fail(500, err)
					return
				}
				encode(records)
				return
			}
		case "cancel":
			if r.Method == "POST" {
				s.mu.Lock()
				defer s.mu.Unlock()
				cancelErr := s.Store.RequestCancelGeneration(r.Context(), id, run.Generation)
				if errors.Is(cancelErr, workflows.ErrStaleExecution) {
					fail(409, cancelErr)
					return
				}
				cancel, active := s.active[id]
				if active {
					cancel()
					s.canceled[id] = true
				}
				if cancelErr != nil {
					if s.Workers != nil {
						_ = s.Workers.CancelRun(context.WithoutCancel(r.Context()), id)
					}
					fail(500, cancelErr)
					return
				}
				run, _, err = s.Store.Load(r.Context(), id)
				if err != nil {
					fail(500, err)
					return
				}
				if !active && (run.Status == workflows.RunStatusQueued || run.Status == workflows.RunStatusNeedsAttention || run.Status == workflows.RunStatusWaiting || run.Status == workflows.RunStatusInterrupted) {
					run.Status = workflows.RunStatusCanceled
					run.Error = "canceled before execution"
					run.FinishedAt = time.Now().UTC()
					if err = s.Store.Save(r.Context(), run); err != nil {
						fail(500, err)
						return
					}
				}
				if s.Workers != nil {
					if err = s.Workers.CancelRun(r.Context(), id); err != nil {
						fail(500, err)
						return
					}
				}
				encode(map[string]any{"id": id, "cancellation_requested": true})
				return
			}
		case "resume":
			if r.Method == "POST" {
				s.mu.Lock()
				defer s.mu.Unlock()
				if requestID := r.URL.Query().Get("request_id"); requestID != "" {
					existing, lookupErr := s.Store.ResumeRequest(r.Context(), id, requestID, r.URL.Query().Get("retry_uncertain") == "true")
					if lookupErr == nil {
						encode(existing)
						return
					}
					if !errors.Is(lookupErr, sql.ErrNoRows) {
						fail(409, lookupErr)
						return
					}
				}
				if err := s.requireReady(r.Context()); err != nil {
					fail(503, err)
					return
				}

				if _, active := s.active[id]; active {
					existing, err := s.Store.ResumeRequest(r.Context(), id, r.URL.Query().Get("request_id"), r.URL.Query().Get("retry_uncertain") == "true")
					if err != nil {
						fail(409, fmt.Errorf("run is already active; no matching resume request"))
						return
					}
					encode(existing)
					return
				}
				admitted, err := s.Store.QueueResume(r.Context(), id, r.URL.Query().Get("request_id"), r.URL.Query().Get("retry_uncertain") == "true", s.MaxQueued)
				if err != nil {
					fail(409, err)
					return
				}
				select {
				case s.wake <- struct{}{}:
				default:
				}
				w.WriteHeader(202)
				encode(admitted)
				return
			}
		}
	}
	fail(405, fmt.Errorf("unsupported operation"))
}
