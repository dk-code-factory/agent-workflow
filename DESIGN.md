# Workflow runtime design

## Admission-time step reuse

Workflow-local `step-definitions` declare typed parameters and a step template.
`use-definition` expands before ordinary parsing, graph/scope validation, native
definition admission and helper asset pinning. Each explicit instance ID owns its
root; structural children use instance-prefixed IDs and definition-local result
references are rewritten before caller bindings are substituted. Handler-local
IDs retain their existing scopes. Bounded expansion rejects cycles, unknown
bindings, collisions and excessive materialization without adding runtime calls
or relaxing placement constraints. Runtime expression binding types are checked
before the corresponding instance effects. Immutable snapshots retain source
declarations, expanded execution structure and source provenance. Recovery uses
existing instance receipts and retained provider budgets. The editor keeps the
authoring representation. See [syntax and limits](docs/REUSABLE_STEPS.md).

## Agent checklists

`agent/run` admits literal `with.checklist` stage structure and shared/local
retry limits. Its owner is effect-free orchestration; the initial task, each
prompt check, each command check and each repair have stable child coordinates.
Prompt and repair turns bind the original opaque agent reference. Durable child
receipts reconstruct stage position and consumed retries after response loss.
Committed nonzero command exits are reusable check outcomes; interrupted effects
retain ordinary replay guards. Checklist exhaustion is terminal and runs before
step lifecycle handlers. Command repairs cannot pass a check without a successful
command rerun. Script diagnostics remain typed data and full streams stay in
artifacts; checklist summaries retain child references rather than duplicating
command streams.

## Ownership and persistence

One controller holds an advisory workspace ownership lock and a private Unix
HTTP socket. Local clients and stdio MCP are handles onto that owner. Queued work
is admitted to SQLite before a handle is returned; the HTTP request context is
not its execution context. An owner supervises active processes until they stop
before releasing the lock. Explicit foreground execution uses the same lock.

SQLite uses WAL, synchronous FULL, foreign keys, and a single connection per
store. Runs contain immutable admitted snapshots and observational result
records. Attempts, events, artifacts, admission request IDs, cancellation
requests, workers, messages, and external-action intents are separate records.
Schema migrations require a live workspace ownership lock, run transactionally,
and retain a consistent pre-upgrade database backup. Inspection uses a separate
read-only open path and never migrates. Worker and external-intent tables are
part of the schema rather than runtime initialization.

Each originating execution has a persisted generation. Resume atomically
validates eligibility, records its request identity and retry acknowledgement,
and queues a new generation without changing the admitted snapshot or prior
attempts. Cancellation observations remain in generation history; a new resume
does not inherit an earlier cancellation. Delayed cancellation requests are
conditional on the generation observed by that request. Claims and run writes
compare generation and owner; terminal writes invalidate that owner. Execution
contexts also fence step admission/completion and reusable-child writes.

Conditional run claims prevent duplicate resume admission. Step admission is
committed before effects and completion is committed before dependencies run.

The controller bounds run admission and shared execution capacity. The DAG
scheduler admits ready jobs, while agent and command operations acquire shared
slots. Reusable workflow controllers do not hold a slot while their child jobs
execute. Their deterministic child run IDs and the shared originating-run
workspace ID preserve recovery and ownership across nested definitions.

Run scheduling reads at most 100 queued candidates in indexed admission order.
Worker scheduling reads at most 100 idle workers with an eligible queued message
and running origin, stopping when capacity is occupied. The next message is
fetched directly through its eligibility index. Committed admission, enqueue,
and completion wake schedulers, with a one-second reconciliation poll. Origin
membership is materialized and indexed. Compact inspection pages default to 100
items (maximum 1,000), with scoped opaque continuation cursors; compatibility
list methods remain available.

## State transitions and uncertainty

Runs transition queued -> running -> succeeded/failed/canceled. Owner loss moves
running records to needs_attention (or canceled when a durable cancellation
request exists). Recovery never starts an uncertain effect automatically.
Explicit resume durably queues the original snapshot, retains successful
jobs, and reconstructs incomplete jobs from successful step attempts. A prior
running/failed/canceled attempt requires `retry-uncertain` before another effect.

Structured-output tasks checkpoint their completed provider result before
validation or formatting. Repair admission and results have separate durable
phases and retain the originating task attempt ID. Schema-only resume validates
cached results or makes bounded tool-free formatting calls; it does not repeat
the task, even when a terminal checkpoint was lost. Explicit resume starts a new
bounded repair allowance while retaining the complete earlier repair history.

New admission and resume share one controller execution-owner routine. It owns
the deadline, error recording, worker shutdown, and active-map/wait-group
completion. Schema 7 persists a finalization barrier before cleanup. It closes worker
spawn/send/recovery, turn claims, broker calls and invocation launch before
joining work. Finalization cancels and joins active turns,
then publishes the terminal result. Cancellation during this cleanup is reflected
in the final outcome; cleanup uncertainty and worker failures require attention.
Prerequisite failures before a claim are retained as execution-generation
outcomes. Deadline release and cleanup precede active ownership removal.

Job repeats retain every iteration. Completed earlier iterations reuse their
step attempts when reconstructing a resumed repeat. Reusable children reuse
stable IDs and admitted records. Exhausted conditions fail the workflow.

Ordered dynamic iteration (`job.for-each`) pins an ordered list, stable string
keys, payloads and resolved child inputs before child admission. Plans fingerprint
the admitted reusable closure, application contracts, roles and execution data.
Schema 9 adds immutable plans and append-only physical item admissions/results;
`IterationJournal` is mandatory only for definitions using this feature. Results
bind the plan and fingerprint their retained content. Child IDs bind parent, job,
key and physical attempt. Each terminal observation commits before advancing;
a successful child can repair a lost item completion without executing again.

Items retain completed, exhausted, provider failure, interrupted and pending
outcomes. Only explicit provider classifications advance after failure; guard,
ownership, instruction, checkout, storage and cleanup failures stop execution.
The aggregate is complete only with at least one completed item and no unresolved
provider failure, interruption or pending item. Exhausted skips can coexist with
completed coverage. Explicit resume retries noncompleted items with new physical
children, retains completed records, and invalidates transitive dependent jobs. Stable logical call identities retain nested
plans and completed inner item checkpoints across physical ancestor attempts.
Ordinary steps bind rendered dispatch inputs; changed completed effect inputs
block replay while read-only aggregation can refresh. Registered item actions use
stable logical identities across physical children, preserving completed effects
and requiring reconciliation for uncertain mutations. Retained action hooks check
bindings and evidence before item/provider dispatch and checkpoint reuse.

Known credentials are redacted from result data, errors, events, and artifacts;
execution IDs/statuses are never rewritten by redaction. Snapshots containing
credential literals are rejected rather than silently changed. Credential
references are resolved again on resume. Legacy JSON records remain read-only
and cannot acquire replay semantics.

## Process and container lifetime

Each invocation runs under a separate guardian process. A private pipe owned by
the controller determines lifetime. Closing the writer, cancellation, or owner
SIGKILL causes the guardian to stop the tool's process group. Normal completion
also stops background descendants. Leaders are observed before reaping so process-group IDs cannot be reused during
cleanup. Linux additionally adopts and stops detached descendants through a
subreaper. macOS detached-process-tree termination remains a release gate.
No orphan decision relies on a stored PID.

Every supervised invocation has an authoritative registry entry containing the
origin, execution generation, logical/physical IDs, runtime identity, ownership
labels, created container ID, and cleanup state. Intent precedes runtime create;
the inert object identity is committed before attached start. Host guardians
write durable completion acknowledgements after stopping owned work. Native
startup recovery uses these acknowledgements and never a stored host PID.

Containers have a non-root Linux PID 1 guardian, a private read-only controller
lifetime mount and bounded resources. A changing heartbeat is required before
effects; a frozen record cannot replay work after VM recovery. Heartbeat loss
stops the workload independently of host runtime availability. PID 1 checks state
and workspace mount permissions before provider/command execution. SDK container
dependencies are Linux image-owned, rather than mounted host native binaries.

Cleanup verifies the runtime endpoint/store fingerprint and every expected
ownership label, then removes by verified container ID. Failed inspect requires
an independently successful exact listing before absence is accepted. Runtime
failure, changed identity, and foreign labels preserve uncertainty and block
conflicting admission. Background reconciliation is bounded and separate from
scheduling. Cancellation and inspection remain usable during an outage.

Command steps and agent roles share execution policy, launch supervision, and
invocation ownership. The command policy is pinned in the admitted snapshot.
Strict cleanup on macOS requires containers; native macOS provides process-group
cleanup. Runtime/image/UID/VM conformance is a separate release evidence gate.

## Shared network containment

A named network runtime is independent of local/container execution mode. Global
selection applies to agents, commands and controller-launched stdio MCP servers.
Admission pins a typed identity/generation/endpoint reference in command policy
and role snapshots. Resume checks that reference without resolving a replacement.
Container ownership retains it for every image/create/start/inspect/remove call.
Each generation has a distinct API socket, closing check/restart endpoint races.

An explicitly prepared root-owned registry owns the installed launcher, enrolled
existing rootful Podman operators, durable membership receipts and forwarding.
The host controller authenticates through Unix peer credentials. A root-owned
supervisor enters pinned kernel namespace handles, drops to the original account
before interpreting workload commands/environment, and runs the existing lifetime
guardian. Caller streams are passed as descriptors; launch environments use
sealed anonymous memory rather than persistent credential files. Caller loss
closes only that invocation's lifetime channel. Root-owned completion receipts
survive controller death; missing receipts preserve uncertainty.

The runtime uses persistent Linux network/mount namespaces, private Netavark,
Aardvark and network-definition mounts, a private resolver, and slirp outbound
networking. Original rootful image storage and container metadata remain shared.
Container mount/credential restrictions remain applicable. Explicit IPv4 TCP
forwarding binds host 127.0.0.1 and can reach runtime loopback; only the runtime
TAP enables route_localnet. Namespace, DNS, API, slirp and forwarding prerequisite
failure closes admission. Docker and non-Linux containment are unsupported.

Stock Codex keeps native configuration, profiles, authentication, approvals and
sandbox handling. An explicitly installed, enabled and trusted PreToolUse/Bash
plugin restores the three admitted routing values inside covered local POSIX
tool commands. A shared Go handler validates an independent admitted-reference
marker and the healthy runtime namespace; the trampoline invokes the protected
prepared launcher. Original provider arguments stay unchanged. Native permission
requests remain native, although the added prefix changes approval-rule matching.
Normal handler failures deny covered work where a valid response can be emitted.

This plugin is a routing guardrail. Forced/skipped hook failure, later rewrites,
direct command RPC and native Codex-managed MCP startup can bypass routing repair.
An independent operator-enabled BPF LSM boundary fences Unix APIs at
`unix_stream_connect` and `unix_may_send`, using resolved peer socket identities.
A root-owned leaf cgroup identifies workloads before execution through clone3;
process descendants inherit it. Only the generation's API/control sockets,
operator-enrolled authentication socket identities, and sockets created by
members of the same cgroup are permitted. Socket inode handles survive in root
member supervisors until guardian completion. Caller credentials, configuration,
streams and provider approval/sandbox authority remain applicable. Restricted
container mounts still exclude host/runtime/authentication sockets.

Frozen BPF maps and pinned links bind enforcement to runtime identity and
generation and survive service death. Launch verifies the exact retained objects;
missing capability, unsupported kernels, missing pins and stale generations fail
closed. Retirement removes an empty cgroup before detaching; uncertain membership
retains durable records and populated cgroups retain enforcement. Saved Podman
and Docker non-Unix container routes fail the caller's pre-exec admission check,
including unselected connections and contexts. Arbitrary remote APIs,
configuration introduced after launch and unrestricted host root remain outside
this network-effect boundary. Private managed provider state does not inherit
user plugin/trust/configuration.

Stop and membership admission serialize under one owner. Container creation
reserves membership durably before effects and cleanup releases it only after
verified removal. Busy/uncertain stop is refused. Restart reconciles native
completion receipts; unknown launches and unresolved reservations require operator
inspection. It never substitutes another generation, prunes shared workloads or
uses a retained PID as cleanup authority. Code Factory direct launches require
explicit adoption of the exported Go launcher boundary in its own repository.

## Providers and workers

AgentRunner remains the workflow compatibility interface. SessionRunner adds
capability reporting, resumable turn IDs, streamed normalized events, and
terminal provider status. CLI compatibility adapters report no resumable session
support. Claude SDK uses a pinned Node bridge with explicit role instructions,
tools, explicit native-token or gateway API-key authentication, and suppressed
native discovery. Native SDK authentication selects a subscription token through
`credential-env` (default `CLAUDE_CODE_OAUTH_TOKEN`) while retaining engine-owned
home/configuration state. It never inherits host API keys/endpoints or copies
native settings and login caches. Container tokens are passed by environment
name, with no credential values in runtime arguments. Codex app-server speaks
bounded newline-framed JSON-RPC and rejects unconfigured interactive requests.
Its managed-discovery policy is not certified, so live worker admission fails
closed for that backend.

Workers and durable ordered messages belong to an originating run. A send is
acknowledged after enqueue commit; duplicate request IDs return the same message
only for identical content. Turn admission decrements the durable grant before
launch. Child grants are reserved from the parent, and tools/depth/count/queue
limits cannot increase. One turn executes per worker. Session IDs are persisted
as they stream, preserving them even if the terminal result is lost. Owner-loss
turns need explicit acknowledgement; they are not silently replayed. Run
cancellation closes workers and stops their active turns.

The external MCP facade has bounded waits and never holds an execution slot.
Provider-internal worker and external MCP tools share a controller-owned broker.
Exact grants and pinned catalogs live in admitted roles; children intersect role
and parent grants. Provider arguments never supply originating/parent identities.
Tool calls journal argument fingerprints and redacted audit data before dispatch.
Identical completed calls return cached results, and deterministic child/message
IDs prevent double creation or grant reservation. Lost external responses remain
uncertain across restart; no idempotency advertisement permits automatic replay.
Unresolved effects prevent terminal success and remain inspectable.

An invocation-wide capacity lease replaces provider ownership of raw slots.
Only an adapter-attested quiescent barrier suspends it, bounded at 128 suspended
invocations per controller. Every result reacquires before provider execution
continues; parallel callbacks share the same lease. The pinned SDK bridge uses
model-stream completion plus native tool permission/completion hooks to certify
its blocked state. A native hook cannot execute after suspension until the
controller restores capacity. Workflow steps and mailbox workers use this same
broker/lease boundary. Canceling or releasing a lease wakes blocked acquisitions.

Claude bridge protocol 2 has startup negotiation, stable upstream tool-use IDs,
bidirectional callbacks/results, progress, partial usage, and interruption.
Codex uses one RPC reader with correlated calls and independent callbacks, plus
graceful turn interruption. Writable provider state is partitioned by origin and
session owner. Native Codex file authentication remains provider-owned through a
reference, with isolated writable configuration. The internal-only external-token
login API is not used. Schema fixtures generated by upstream 0.173.0 are pinned;
managed policy and quiescence remain uncertified, so worker/tool-subset admission
stays closed for that backend.

## Usage and operational readiness

Usage invocations are admitted before provider calls. Durable observations pin
origin, task attempt, repair or worker-turn identity, provider/model and session.
Claude input normalization includes cache reads and creation; raw outputs remain
unchanged. SDK message counters replace observations with the same message ID.
Codex thread totals become transactional deltas against persisted session
counters; the last-request snapshot is not a turn total. Cached task checkpoints
are counted once, while each actual repair and worker turn has its own identity.
Historical records are backfilled transactionally during schema migration.

Provider-reported cost is retained without prices or estimates. Unknown cost is
null, with known reported cost separately visible. Missing terminal usage retains
partial observations and an incomplete flag. Status, usage CLI, HTTP and MCP
share these normalized summaries. Counter regression remains explicitly
incomplete rather than claiming precise totals.

Liveness is separate from readiness. Admission and scheduling check storage
writes, scheduler heartbeat, cleanup prerequisites, private state permissions,
and state/temporary filesystem capacity independently. Defaults are 64 MiB and
128 free inodes, configurable per controller. Cancellation and inspection remain
usable while admission is unavailable. Metrics use the private Unix socket and
bounded state labels, with no run IDs or prompts. Structured logs omit prompt
content and rotate at 10 MiB with three retained files.

## Development actions and publication

Registered application Go actions use `action/<name>` and a separate frozen
registry. Their admitted manifest pins immutable implementation identity, derived
object schemas, and explicit read-only/mutation classification. Schema 8 links
action provenance and reconciliation history to step attempts. Action admission
and completion atomically update both records under the originating execution
fence. Successful job, repeat, and reusable-child reuse first validates current
contracts, bindings, and retained evidence through application-owned read-only
hooks. Lost mutation responses require receipt reconciliation: completed results
are validated and committed, absence proofs commit before retry, and unknown
outcomes remain blocked regardless of uncertain-retry acknowledgement. Application
code owns authority and receipt storage; the CLI does not load Go plugins.

The controller pins a Git baseline before admitting development actions. Writers
get detached worktrees, or independent repositories for containers. Reviewers
get fixed independent clones. Commit actions record intent before staging and
commit, and reconcile an action footer after uncertain completion. Integration
serially cherry-picks writer commits, retaining conflicts and unexpected heads.
The caller's branch and dirty files are not used for implementation or moved.

Publication policy fixes repository, base, remote, required check job IDs, and
independent review job IDs. Checks/reviews must refer to the final commit;
reviews must report clean. A managed clean workspace, matching remote, and
run-specific branch are required. Intent precedes push/PR effects. After an
uncertain response, remote SHA and exact PR head/base/repository are reconciled.
A create-request marker prevents a second create when a prior result remains
uncertain. Unexpected remote changes stop publication. There is no merge action.

A controller-owned pre-push guard checks the remote SHA advertised during the
actual push negotiation, then invokes any existing pre-push hook with the same
input. Git receive-pack's ordinary ref comparison catches later races without
force. Configured workflow check/review reports remain a trusted input.


## Durable external input

`durable-external-input-v1` adds an optional ExternalInputJournal extension.
SQLite schema v10 persists immutable input requests, originating and physical
execution identities, evidence correlation, unique answer identities and lifecycle
history. `input/wait` commits its gate before exposing waiting. It holds no slot;
independent invocations drain and supervised cleanup finishes before the origin
publishes nonterminal waiting and releases controller capacity. Dependent jobs
remain undispatched. Reusable calls, repeat attempts and ordered items retain
the same waiting child and reuse completed checkpoints.

Answer acceptance and continuation intent commit together. The sole controller
scheduler queues a new generation only after all questions are answered and the
previous owner's cleanup has finished. Restart reconstructs safe suspension while
uncertain effects require attention. Snapshot, action contract, binding and
retained evidence verification precede consumption and dependent execution.
Applications use preparation, wait, then re-preparation with the accepted answer.
Interruption durably pauses continuation while preserving questions and answers;
Resume clears the pause, and Cancel invalidates outstanding gates. Waiting and
interrupted origins remain protected from retention. Restore retains answers and
quarantines continuation behind the existing uncertainty acknowledgement.

## Retention and database recovery

An exclusive retention journal freezes each origin's removal plan before effects.
Every worktree/directory removal moves through planned/removing/removed, and
record deletion plus the completion tombstone commit atomically. A crash after
filesystem removal can repeat the same step safely. Retiring origins cannot
resume. Owned provider/session and invocation directories are removed without
following native-authentication links; shared legacy provider state and caller
files are preserved.

Backups use SQLite's consistent snapshot mechanism, including committed WAL.
Restore validates integrity, foreign keys and schema, retains pre-restore state,
and atomically replaces the database under exclusive ownership. Restored
non-successful runs and mailboxes are quarantined because post-snapshot effects
cannot be assumed absent. Old queued messages never automatically replay.
Recovery bundles add engine-owned managed workspaces and provider state while
excluding native credential stores; original Git administration and matching
managed paths are still required where worktrees use shared administration.


## Captured native admission and orchestration

Captured-plan inspection operates on classified immutable memory and reports
configured runtime selection independently of runtime availability or effects.
Supplied-input native controls use the bounded production renderer; runtime
results and conditional/iterated occurrences remain explicitly pending. A bound
versioned orchestration envelope records exact package/request, secret-reference,
registered-action and helper boundaries, without granting unknown branches.

Actual execution retains ordinary preflight and policy admission. Each physical
occurrence obtains an independent owned snapshot-digest witness after source and
runtime admission, and each imminent native target repeats shared selected-role,
model/output/workspace/turn/tool/grant checks. Family recovery verifies root
capture, independent witness links, captured reusable edges and committed ordered
item admission before effects. Completed and uncertain work retain original
identities; durable answers continue the same occurrence. Ambient unrelated
controller callbacks remain unused; opaque controller action authority is not
inferred from an envelope. See `docs/PLAN_ADMISSION.md` for the bounded contract
and deterministic evidence.

## Scoped dispatcher sessions

The installed Python dispatcher calls a closed typed engine port. Session
admission binds an enclosing request and subsidiary correlation key to exact
captured package/host/source, workspace, workflow, inputs, result coordinate and
native-plan identity. The controller independently recaptures bytes and compares
its actual configured runtime before returning capability evidence or admitting
work. A configured embedding boundary contributes its own identity; no dispatcher
payload can grant one. Ordinary package and dispatcher routes retain their
existing authority boundaries.

Private durable one-shot receipts precede transport send and controller
preparation. Missing lookup never permits replay of an unresolved start. The
existing admission journal reconciles the original run, preserving deadlines,
workers, turns and helper effects across host/controller restart. Standard
retained reads bootstrap the actual engine from owned captures; boundary-bound
reads require the original configured controller.

Purpose-specific results expose one validated native structured value plus
controller-owned policy and admitted-model evidence. They cannot project full
runs, provider settings, arbitrary outputs or model-claimed policy. Scoped gate
reads preserve original/physical identities, evidence/question payload, lifecycle
and retained answers without adding answer authority. See
`docs/PLUGIN_AUTHORING.md` and `docs/ISSUE_227_EVIDENCE.md`.
