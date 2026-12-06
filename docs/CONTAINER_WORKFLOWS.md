# Container workflow execution

The container runtime foundation provides typed image inspection, inert create,
attach/start/wait, exec creation/attachment/inspection, and verified removal.
Docker uses the official Go SDK with API version negotiation. Podman has a
separate CLI backend. Existing command/provider policies and legacy invocation
records retain their existing transport and cleanup behavior.

Users supply their own container images, including the tools their jobs need.
The project does not distribute a default worker image. Repository-built images
are CI fixtures only.

New runtime users retain a `containerapi.Selection` and the resolved
`containerapi.Image` before admission. Image tags can be inspected locally; the
create request requires the resolved `sha256` content ID. No operation pulls an
image, logs in to a registry, or provisions a runner. Docker execution currently
supports local Unix socket endpoints; remote TCP/SSH/TLS Docker endpoints fail
explicitly. Podman selects its executable and local environment once; named
connections require an explicit retained endpoint. These limits do not change
legacy invocation recovery.

Podman completion waits use a fixed 10 ms polling interval with the original
caller context and held container ID. The runtime's workload exit status remains
authoritative. A selected Podman version that rejects the interval fails the
operation; the engine does not substitute attachment status or retry with a
different runtime.

`runtimeexec.LaunchContainer` records ownership intent before creating an inert
container and records its returned ID before start. A lost create response is
reconciled using the retained name and exact ownership labels. Cleanup verifies
the endpoint/daemon identity and ownership before removal, then verifies absence.
An API error cannot establish absence. Unconfirmed cleanup remains uncertain and
blocks new execution through the existing invocation journal.

The typed policy builder enforces a non-root user, read-only root filesystem,
dropped capabilities, no privilege escalation, PID/memory/CPU bounds, private
`/tmp`, explicit environment values, and permitted workspace/private-state mounts.
Networking defaults to `none`. An operator can enable ordinary outbound
container networking with `execution.network: bridge` in `agents.yml`:

```yaml
execution:
  mode: container
  image: ghcr.io/example/python-tools@sha256:FULL_IMAGE_DIGEST
  runtime: docker
  network: bridge
  writable: true
```

The policy applies to shared job containers and standalone Docker steps and is
retained in their admitted contract. `network` accepts only `none` or `bridge`;
host networking, other containers' namespaces and named networks are rejected.
Provider roles can declare `execution: {mode: local}` to use their host runtime
instead of inheriting this container policy. Existing provider/command container
launches keep their runtime's default network when the option is omitted and
honor an explicit value when supplied.

`network` cannot be combined with `network-runtime`. The typed launcher still
explicitly rejects `network-runtime`; the existing network-contained launcher
remains supported.
Runtime sockets and ambient provider credentials are not mounted or forwarded.

An independent host guardian watches a private controller lifetime pipe and can
remove the owned container after controller death. Inside the container a static
Linux PID 1 guardian requires an advancing controller heartbeat before launching
work and stops descendants when that heartbeat expires. Ordinary Linux images
need no guardian/action labels. Existing guardian-equipped images remain usable.

Every distribution, including macOS, includes Linux amd64 and arm64 guardians in
`guardians/` plus `checksums.json`. Runtime selection verifies a regular executable
file, SHA256, ELF architecture and static linkage before mounting the selected
binary read-only at `/engine-guardian/guardian`. The launcher rejects a guardian
whose platform differs from the admitted image before creating a container.
`make build` builds both variants
for development. Releases include and independently verify both variants.

Structured helpers and retained helper bundles use the same owned runtime.
Existing typed Go actions remain supported.

Deterministic tests use fake Docker HTTP APIs, fake Podman executables and
private temporary directories. Actual Docker/provider/publication conformance
is separate and opt-in.

## Shared job containers and Docker steps

A mapping container can omit `image`, for example `container: {files: [helpers/]}`.
It inherits `execution.image` from a configured container execution policy. The
engine resolves and pins that image before admission; recovery retains it even
if current configuration changes. Omission fails when no container execution
image is configured. Explicit image strings retain their syntax.
An empty explicit image or a missing configured container image is an error.

```yaml
jobs:
  build:
    runs-on: local
    container:
      image: ubuntu:24.04
    steps:
      - run: echo ready > /tmp/build-status
      - run: cat /tmp/build-status
      - uses: docker://ubuntu:24.04
        with:
          entrypoint: /bin/sh
          args: '-c "echo separate container"'
```

`container: ubuntu:24.04` is equivalent to the image mapping above. Admission
resolves locally available tags to immutable image content IDs and retains the
selected endpoint, daemon, platform and guardian. Execution never pulls images.
`runs-on` supports `local` only; `ubuntu-latest` is explicitly unsupported.

Commands share a lazily created job container through each job iteration. `run`
defaults to `sh` inside that container; explicit shells are respected. A Docker
step uses a sibling container, the same permitted workspace mount, and separate
private state and `/tmp`. Image ENTRYPOINT and CMD are preserved unless
`with.entrypoint` replaces the executable or `with.args` replaces CMD. Arguments
support single/double quotes and backslash escaping, preserving empty arguments
and whitespace, with no variable expansion, command substitution or globbing.
Docker overrides and image selections are static.

The first runnable command acquires one capacity slot for the job. Sequential
execs and sibling steps reuse it. Every exec is recorded before effects and runs
under its own descendant supervisor and heartbeat. Cancellation stops that
command's heartbeat; unconfirmed cleanup blocks later execution. Job teardown
verifies container absence before terminal job completion and releases capacity.

Shared job containers initially support sequential command/Docker steps and
sequence blocks. Parallel blocks, waits, providers and other action targets must
use a separate job. A reusable-call job cannot also declare a container: the
called workflow owns that selection, including nested reusable calls.

After owner loss, cleanup must be verified before another container is created.
An unfinished shared job that already completed ordinary commands requires a new
run: completed commands are never replayed to reconstruct transient state.
Structured helpers can recover through validated durable checkpoints without
reconstructing transient container state.

In the editor, **Job container image**, **Docker entrypoint** and **Docker
arguments** support source-preserving edits, export and Undo/Redo. Converting a
job into a reusable call reviews removal of its container. Docker image changes
retain command overrides; conversion to another step kind reviews their removal.

## Structured helpers

A command in a job container, or a Docker step, can opt into the engine's durable
JSON lifecycle:

```yaml
schemas:
  CaptureOutput:
    type: object
    properties: {head: {type: string}}
    required: [head]
    additionalProperties: false
jobs:
  capture:
    container: ghcr.io/example/python-tools:local
    steps:
      - id: current
        argv: [python3, /opt/helpers/capture.py]
        protocol: action-v1
        effect: read_only
        input-schema:
          type: object
          properties: {repository: {type: string}}
          required: [repository]
          additionalProperties: false
        output-schema: CaptureOutput
        input: {repository: "."}
        env: {TOKEN: '${{ secrets.token }}'}
```

Both schema fields require an object schema, either inline or a name in the
owning workflow's `schemas` map. Names remain names in admitted definitions.
Unsupported schema keywords are rejected. Effects are explicitly `read_only`
or `external_mutation`. Omitted business `input` defaults to `{}`. Business data
renders once, preserving JSON numbers, arrays, objects, booleans, null and literal
expression-looking strings supplied by a whole expression. Commands and container
settings are static; structured commands cannot interpolate inputs or secrets.
Structured helpers cannot own or appear inside ordinary command lifecycle
handlers.

A Linux helper that must pass the physical caller end to its own subprocesses
can declare `caller-deadline: original-context-v1` beside `protocol: action-v1`.
The captured declaration participates in implementation and recovery identities.
It adds one ephemeral `caller_deadline` member to each hook request:

```json
{"version":1,"clock":"linux-clock-monotonic-v1","end_ns":123456789,
 "scope":{"phase":"execute","context":{"run_id":"original","job_id":"job",
 "step_id":"helper","iteration":1,"attempt_id":"attempt","attempt":1,
 "generation":1,"operation_key":"operation"},
 "runtime_owner":{"run_id":"current","generation":2}}}
```

`end_ns` is an absolute Linux `CLOCK_MONOTONIC` timestamp converted conservatively
from the existing caller context before the per-hook timeout is applied. This
extension adds no duration and changes neither cancellation nor the shorter hook
execution timeout. The original action coordinates and current runtime owner
must match the enclosing request. Credential references and execution fingerprints
are excluded. The helper must intersect this end with its existing local limits,
stop and reap owned descendants before returning, and never retain the timestamp
as recovery authority. Missing or expired caller deadlines, cancellation and
non-Linux opt-in fail before helper dispatch. Without the declaration the
historical action-v1 request bytes remain unchanged. This scope identifies a
helper hook; it is not the installed dispatcher's source-selection scope.

Completed physical container helpers can explicitly opt independently safe
validators into two-operation revalidation inside an existing recovery barrier:

```yaml
revalidation:
  version: 1
  input-field: operation
  values: [snapshot_request, prepare]
```

The selected top-level input member must be a required, nonnullable string in the
input schema. Declare exactly two distinct literal values. If the property has
an enum, it must include both values. This is an admitted promise that validators
for those values can independently observe retained evidence concurrently,
including when another validator reports ordinary evidence drift. It does not
permit concurrent handlers or reconciliation. A generic dispatcher must route
those exact input values to audited independent implementations; its command name,
`read_only` effect or reported capabilities do not establish that promise.

The declaration, helper bundle and physical implementation are fingerprinted.
Changing them requires a new run. Each selected completed operation still gets
fresh bindings followed by its own checkpoint validation, with separate physical
containers and authentication for both phases. The engine joins all cleanup and
reports failures in retained selection order before advancing. Pairs are limited
to adjacent eligible operations of the same admitted implementation. Missing
opt-in, other input values, registered Go hooks and custom execution boundaries
remain serial. A pair needs a spare slot from the existing global execution
capacity; without one it stays serial. No barriers, current checks or physical
observations are removed. Successful container lifetimes can overlap; launch
setup is serialized, and failed-launch cleanup can delay its waiting peer.

The engine sends exactly one JSON request on stdin. The helper writes exactly one
JSON response on stdout and diagnostics on stderr. Requests and responses are
limited to 1 MiB each; diagnostics are limited to 4 MiB. Extra documents, unknown
response fields, wrong versions/phases, oversized streams and nonzero exits fail
the phase. The configured timeout applies to each phase (default five minutes).
Recovery requests include input, bindings and the retained result within the same
1 MiB limit. The engine checks that combined budget before execution and durable
completion, reserving space for future ownership metadata. Oversized results fail
without releasing an admitted mutation for replay; recovery still requires
authoritative reconciliation. Keep bindings and results compact or use references
to application-owned evidence.

Every request has `protocol: "action-v1"`, `phase`, the original action `context`,
the current `runtime_owner` (run ID and generation), and schema-validated `input`.
Checkpoint phases also receive `checkpoint: {bindings, result}`. The context
contains stable operation key, original run/job/step/iteration, attempt identity
and generation. `context.execution_fingerprint` is an opaque identity binding
the admitted workflow closure, helper implementations, native definitions and
execution/provider configuration. Helpers can bind evidence to it without
receiving configuration values. It is stable across recovery and unchanged
replacement executions; changed configuration produces a different identity.
Current runtime ownership stays separate on recovery. Verified native dispatcher
helpers can independently query their current hook's capability for the original
root and admission binding with [`get_current_run`](TASK_STATE.md#authenticated-current-helper-identity).
The query authenticates the hook and freshly verifies retained state; copied
context or runtime-owner JSON alone does not establish current invocation identity.

Responses always repeat `protocol` and `phase`. The phase contracts are:

| Phase | Response fields | Application behavior |
| --- | --- | --- |
| `bindings` | `capabilities`, `read_only_phases`, `bindings` | Read-only capture of stable resource bindings |
| `execute` | `result: {output, evidence?, receipt?}` | Perform the declared operation |
| `validate_checkpoint` | `valid: true` | Read-only verification of retained output/evidence/receipts |
| `reconcile` | `outcome`, `proof`, and `result` when completed | Read-only observation of an uncertain mutation |

Bindings must advertise `bindings`, `execute`, and `validate_checkpoint` in
`capabilities`, and `bindings`/`validate_checkpoint` in `read_only_phases`.
Mutation helpers must also advertise read-only `reconcile`. Reconciliation returns
`completed`, `no_effect`, or `unknown`; completed/no-effect outcomes need non-null
proof. Unknown observations are journaled and block another mutation attempt.
A valid JSON response alone does not prove that an external effect completed.

Helpers use the existing action journal: admission precedes execution, validated
completion precedes dependents, and all retained checkpoints are validated before
successful job/reusable-child shortcuts. Repeated/reusable calls retain distinct
logical operation identities. Lost responses or completion commits reconcile
without blindly replaying effects. Fully completed runs acquire a separate owned
validation execution before launching any verification container.

Execution phases can use the shared job container. Binding, validation and
reconciliation phases use independent containers with the same admitted image,
command and policy. All phases have invocation records, current ownership,
capacity, deadlines and verified cleanup. Do not use transient `/tmp` or `/state`
as durable evidence: receipts and bindings belong to application-owned resources.

`env` is an explicit mapping on command/Docker steps. Ordinary command values may
render expressions; structured helper values are static strings or a direct
`${{ secrets.NAME }}` reference. Declare/forward credentials through the existing
reusable-workflow secret interface. Only symbolic credential aliases are retained;
values resolve for the current execution and remain outside snapshots, contracts
and identity fingerprints. Existing redaction applies to results and diagnostics.
Environment declarations never interpolate credentials into the pinned command.

The editor's **Helper protocol and environment** section supports protocol,
effect, input and both schema forms. Export preserves names and mappings, and
following steps receive suggestions from structured output schemas. Business
fields use explicit output paths such as `${{ steps.current.outputs.head }}`;
dependency references use `${{ needs.capture.steps.current.outputs.head }}`.


## Retained workflow-local helper files

```yaml
jobs:
  capture:
    container:
      image: python-git:local
      files: [helpers/]
    steps:
      - argv: [python3, -B, /actions/helpers/capture.py]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
      - uses: docker://python-git:local
        # Omit files to inherit the job bundle, or replace it explicitly:
        files: [alternate_helpers/]
        with: {entrypoint: python3, args: '-B /actions/alternate_helpers/report.py'}
```

`container.files` and Docker-step `files` are engine extensions, resolved relative
to the owning workflow definition. Only declared regular files and recursive
directories are captured. Paths normalize without traversal; absolute paths,
symlinks, special files and conflicting duplicate destinations fail admission.
Each bundle is bounded to 32 MiB and 4,096 files. Nested Python imports and
executable bits are preserved (read-only 0444 or executable 0555 in storage).
A Docker step inherits the job bundle unless it supplies its own replacement;
`files: []` explicitly replaces it with an empty bundle.

Image-baked helpers require no `files` declaration. Bundled helpers mount at
`/actions` read-only in every lifecycle phase, including standalone recovery
containers. Commands, protocol, schemas, effect, resolved runtime policy, immutable
image, guardian checksum/platform and bundle content digest define the admitted
implementation contract. Tags and guardian installation paths are not content
identities. Moving a release can supply the exact same verified guardian binary.

Admission stages and fsyncs helper content before committing a snapshot and
immutable database manifest/reference. Assets live under the originating run's
`assets/<origin>/<digest>/` directory; this version does not deduplicate across
runs. Resume uses that retained bundle even if workspace helpers or YAML change
or disappear. Missing files, extra files, changed modes, corrupt checksums or
missing database references block execution and completed checkpoint reuse.
Owned startup recovery removes marked abandoned staging directories and
uncommitted bundles while preserving other runs' committed assets.

Schema v12 adds immutable asset manifests and run references under the existing
exclusive ownership and retained pre-upgrade backup process. Recovery bundles
include verified referenced assets. Database-only backups include manifests and
checkpoints but omit helper bytes: portable recovery requires the database plus
referenced asset files, the retained local image, and the matching guardian.
Retention journals removal of only the originating run's assets and private
container state before deleting database references; interrupted removal resumes.

The editor provides **Job helper files (YAML)** and **Docker helper files (YAML)**,
preserving scalar/mapping images, export, reviewed conversion and Undo/Redo.
Complete [portable examples](../examples/container-workflows/README.md) include
nested reusable calls, a capture helper, a simulated mutation, recursive imports,
all lifecycle phases and explicit credential injection.

Supported workload platforms are Linux amd64 and arm64 on Linux/macOS hosts with
a compatible local Docker daemon or selected Podman store. Other image platforms
and unsupported runtime/transport choices fail admission. Actual container and
provider conformance remains an explicitly selected check; the normal test suite
uses fake APIs, local Python helpers and disposable SQLite storage.

## Persistent package state

An admitted plugin workflow can declare named, writable directories for its
shared job containers and standalone Docker helper steps:

```yaml
persistent-state:
  ledger:
    mount-target: /cf-workflows-state
jobs:
  helper:
    container: {image: ubuntu:24.04, files: [helper]}
    steps:
      - argv: [/actions/helper]
        env:
          CF_WORKFLOWS_STATE: /cf-workflows-state
```

Declare the resource in every reusable workflow that needs it. The name selects
one directory within the admitted package and target workspace; the mount target
selects its container path. Helpers set their application environment explicitly.
The workflow cannot supply a host source path. Unpackaged workflow execution
rejects these declarations before container launch. Discovery for other workflows
in the reusable workflow closure may occur before rejection.

The engine selects
`${XDG_STATE_HOME:-$HOME/.local/state}/agent-workflow/plugin-state/repositories/<workspace-hash>/<package-name>/<resource-name>`.
`workspace-hash` is the lowercase SHA256 of the raw bytes of the canonical absolute
target workspace path. Neither the package version, skill, run ID nor container
ID changes the namespace. Separate helper steps, fresh or replacement runs and
resume use the same directory. Different package names and target workspace paths
use separate directories. Changing a package name or moving the target checkout
selects a different namespace; migrate the corresponding state while all writers
are stopped. Installing a new package version under the same name reuses state,
so the application owns any data migrations and concurrency control.

The host directory and every existing ancestor must be real directories without
symlinks. The source must be valid UTF-8 so runtime transport preserves its exact
bytes. It must be disjoint from the workspace, engine state and other
engine mounts, and cannot be the host home directory or an ancestor. Mount targets
must be valid UTF-8, static, clean absolute container paths, disjoint from one
another and reserved mounts such as `/workspace`, `/state`, `/actions`, `/engine-task-state`
and `/engine-guardian`; home, temporary and kernel paths are also reserved. The
checks run again before container creation. Missing directories are created with
0700 permissions. When the engine runs as root, the launcher sets the leaf's owner
to the admitted non-root container UID/GID, as it does for private container state.
Changing runtime identities can require an operator to migrate application file
ownership. Symbolic package/resource/target declarations participate in retained
definitions and action identities; resolved persistent host paths do not.

These directories hold application ledgers, repository leases and artifacts
outside the checkout. They differ from fresh `/state`, immutable `/actions` and
the scoped task-state RPC socket. Run retention leaves them intact because other
runs may still use them. The engine does not garbage-collect or lock application
records inside them.

For backup, stop all controllers and other application writers using the target,
then create the engine recovery bundle and separately archive the corresponding
`plugin-state/repositories/<workspace-hash>/` tree. Preserve directory/file modes,
UID/GID ownership and all application database sidecars; the application may offer
a database-specific consistent backup procedure. Neither database-only backup nor
`agent-workflow bundle` includes these external mutable directories. Keep both
archives together privately. Before resume, restore application state into the
same engine-selected namespace with compatible ownership, then restore the engine
bundle/database using the stopped-owner recovery procedure. If the checkout or
state-home path changes, migrate the application tree to the new namespace first.


## Optional container-free read-only dispatcher fixture

`TestGeneratedDispatcherRoutesOnReadOnlyBind` is a Linux-only deterministic
fixture. It uses the private user/mount namespace pattern maintained by the
filesystem fault tests, with existing owned process supervision. It does not
launch containers, real providers, credentials or publication effects. Existing
Python 3.11+ and util-linux `unshare`, with private user/mount namespaces enabled,
are explicit prerequisites. Missing selected prerequisites fail qualification.
No installation, elevated setup or host mount change is performed.

```sh
AGENT_WORKFLOW_TEST_READONLY_DISPATCH=1 go test -count=1 -timeout=3m ./pkg/plugins -run '^TestGeneratedDispatcherRoutesOnReadOnlyBind$' -v
```

Each generated Codex/Claude package is relocated to a disposable path with
spaces. The helper verifies an actual namespace distinct from the inherited
parent namespace and private propagation before binding only that owned package
read-only. A normal-mode owned file overwrite and nested creation must each
raise `EROFS`, while separate workspace/cache writes succeed. After the owned
helper and descendants join, the host mount table for the fixture and its full
physical entry/byte/mode inventory plus captured manifest/digest must remain
unchanged. No package chmod substitutes for a read-only mount.

The declared procedure executes through `Dispatch` with fake engine operations.
Separately, the generated isolated launcher uses the existing fake-engine
archive and local gh-help fixture to verify exact argv and Python identity.
These are distinct fixture observations, not end-to-end real-engine execution.
Hostile workspace imports/environment must not replace either interpreter or
the package bootstrap. An unselected skip is not qualification; a failed or
uncertain selected helper stops the sequence and retains its disposable fixture
for inspection. Actual namespace execution remains a separately selected check.
