# Workflow plugin authoring contract

Start with the [clean-checkout walkthrough](../examples/workflow-plugin/README.md)
for a maintained dual-host project, both workspace provider configurations and
deterministic approval/recovery fixtures. The built-in build-workflow skill
uses these commands only after requirements clarification and explicit approval
of a complete implementation/test plan.

`agent-workflow plugin init [--workflow FILE] NAME` creates a new directory named
NAME. `agent-workflow plugin add-skill --plugin DIR --workflow FILE NAME` imports
another skill into an existing project. Flags precede positional arguments. These
commands work offline without host CLIs, provider credentials or dependency
installation. Initialization refuses an existing destination. Import preserves
existing skill, workflow and resource files and creates new paths exclusively.
`add-skill` atomically rewrites `plugin.yaml` to append its binding; descriptor
comments and formatting can change.

The version 1 descriptor uses this format:

```yaml
schema-version: 1
name: example-plugin
version: 0.1.0
engine-version: 0.2.20
hosts: [codex, claude]
skills:
  - name: example-plugin
    path: skills/example-plugin/SKILL.md
    workflow: workflows/main.yml
resources: []
```

Plugin and skill identities use lowercase letters, digits and hyphens, starting
with a letter. Each skill has a distinct identity, SKILL.md path and workflow
binding. Both versions are exact semantic versions without a `v` prefix; the
plugin version can differ from its required engine version. Initialization pins
the engine release compiled into the CLI. Unknown fields and schema versions,
duplicate identities/bindings, invalid paths and missing metadata fail with the
affected file in the diagnostic.

Each SKILL.md has YAML frontmatter containing `name` and `description`, followed
by its instructions. Its name must match the descriptor binding. Workflow
`on.workflow_call.inputs` declarations own input types, defaults and requiredness;
there is no second input schema in the descriptor. An ordinary manual entry
workflow may omit workflow_call; called reusable workflows must declare it.

Import discovers the local reusable-workflow closure with the engine's existing
parser and validator, including expanded reusable step definitions. It includes
shared YAML agent definitions (including literal selection choices and directory
references) and the helper files explicitly declared on job containers and Docker
steps. It visits nested blocks and lifecycle handlers. It preserves relative
agent/helper resolution, declared input contracts and executable modes. Reusable
job references are rewritten into a skill-specific `imports/NAME/` namespace.
Workflow YAML is reserialized. Decoded defaults, prompts, command arguments
and lifecycle values remain unchanged, including leading blank lines.
For a workflow with reusable calls, import checks the exact declared references
at ancestor roots and requires one root containing the complete closure. This
preserves workspace-relative namespaces, including sibling namespaces. Ambiguous
roots fail instead of choosing different dependencies. Without reusable calls,
the source root is the parent of the nearest `workflows/` ancestor of FILE, or
FILE's directory for a standalone file. Parent-relative agent references must
stay inside the selected root. Missing dependencies, remote or dynamic workflow refs,
symlinks, path escapes, unsupported definitions and output collisions fail.
Import copies no undeclared repository files. The project-level `resources` list
can explicitly declare additional contained files or directories for packaging.

## Host dispatcher declarations

The optional skill binding below reserves protocol version 1 for a packaged
Python host procedure. Generated skills use one `plugin dispatch` route through
the shared exact-engine bootstrap. `plugin run` rejects these bindings so direct
workflow admission cannot bypass the procedure. Ordinary plugins retain their
existing build and invocation behavior.

```yaml
skills:
  - name: example-plugin
    path: skills/example-plugin/SKILL.md
    workflow: workflows/main.yml
    host-dispatcher:
      protocol-version: 1
      entrypoint: host/main.py
      dependencies: [host/library, host/data/settings.json]
```

The entrypoint names a regular `.py` source file. Dependencies explicitly name
additional files or directory trees, including data and empty directories. All
paths must be canonical package-relative paths; no expressions, absolute paths,
traversal, symlinks, duplicate declarations, or dependency on the generated root
`plugin.yaml` is accepted. Existing package closure size, entry and portable-name
limits apply. Compiled Python and native-extension files (`.pyc`, `.pyo`, `.so`,
`.pyd`, `.dll`, `.dylib`, case-insensitively) in this closure are rejected.

`plugins.Capture` retains the declared source/data bytes without importing or
executing them. `CapturedPackage.DispatcherManifest(SKILL)` returns their sorted
path, kind, original mode, size and SHA-256 identities together with the selected
skill, entrypoint, explicit entrypoint-parent module root and protocol version;
its `Digest()` is the SHA-256 of the
version-1 JSON struct encoding. The manifest excludes unrelated workflow assets
and undeclared neighboring modules. Capture and descriptor/binding accessors own
independent copies. The full package digest also covers these declarations and
host files. These digests identify content; they do not authenticate its author
or prove that Python imports are complete or isolated.

The verified engine prepares isolated Python startup (`-I -S -B`),
verifies a supplied expected host manifest against captured bytes, and imports
declared Python entirely from memory. The isolated generated launcher loads the
shared bootstrap by exact file path and supplies its actual interpreter to the
engine. It does not select a second Python from the target's PATH. Invoke it
directly or with Python `-I -S -B`, followed by:

```text
exec -- plugin dispatch --plugin-root ROOT --workspace REPO --request-id ORIGINAL --request-file REQUEST.json SKILL
```

Request files are race-checked regular JSON files bounded at 1 MiB. Context's
`scope` identifies original request bytes, source/host and workspace. Consumers
pass that exact scope in their typed start intent after their own procedure.

The version-1 callable contract is `dispatch(context, engine)`. Context contains
the selected skill, package and host digests, explicit module root and request
JSON. The entrypoint's parent is the sole module root: for `host/main.py`,
`from lib.helper import stage` resolves only declared `host/lib/helper.py`.
Declared regular and namespace packages are supported; the module root itself
cannot be a package. Python source outside that root, ambiguous module/package
aliases, standard-library/builtin name collisions and syntax errors reject
before entrypoint execution. Imports do not add any directory to `sys.path`.
Isolated startup excludes target cwd, `PYTHONPATH` and site startup. Imports
resolve from the captured closure or the selected interpreter's standard-library
and builtin namespaces; undeclared names cannot fall through to third-party
files in interpreter search directories. Standard-runtime namespaces, including
their submodules and extension modules, remain part of the trusted interpreter.
All undeclared data reads through `engine.read_asset` reject; that accessor
requires an exact manifest path and returns immutable bytes.

The loader separates developer stdout diagnostics from bounded JSON protocol
frames. Its initial capture read uses the exact encoded length supplied by the
engine, including repeated metadata, base64 padding and JSON escaping expansion.
Captured bytes, path counts and request limits still apply before serialization.
Its internal transport recognizes only the typed package/request operations and
the scoped native-session operations described below. A private
version-1 bridge validates typed scopes/intents, rejects unknown or duplicate JSON
fields and binds exact original request bytes, request ID, skill, workspace and
source/host/derived identities. It accepts named secret environment references;
it does not carry arbitrary commands, engine arguments or permissions. A transport
callback is not admission evidence or engine/provider authority. The consumer
Python is trusted developer code: dependency containment is not a sandbox against
malicious code or arbitrary filesystem/process operations performed by that code.

The primitive reuses the existing engine process guardian and an owned context
for cleanup. Cancellation, protocol rejection and Python leader exit terminate
the owned process group, including ordinary staging children that inherit the
protocol or diagnostic pipes. Linux also adopts and reaps descendants through
the existing guardian. Its documented macOS limitation for detached process trees
still applies. A bounded wait limits inherited-pipe cleanup; the primitive adds
no separate process supervisor and does not retry interrupted host effects.

Private admission preparation independently captures original and derived
packages, verifies each selected host manifest against its declared generated
record, and requires an unchanged host closure. The controller preparation
helper repeats this capture and checks its workspace and exact engine version;
caller digests cannot attest bytes to the controller. Generated records identify
content, not publisher authentication or proof that semantic admission ran.
Normal packaged Admission still rejects host-bound bindings. Build reserves
`dispatchers/SKILL.json`, computes its manifest from normalized final bytes/modes
and rejects dependencies containing generated records. All identity-bound modes
remain exact: a read-only mount preserves them; chmod can change package identity.

Dispatcher provenance is copied into the existing immutable admitted package
snapshot. A safe retained projection contains only run ID/status, selected
package identity and original request/content/workspace/source/host identities.
It omits source bytes, asset paths, inputs, outputs, secrets, roles and provider
settings, and verifies retained package assets without consulting the old
installation or running host code. Ordinary status behavior is unchanged.


### Bound enclosing workflows

Use the distinct enclosing-workflow operations when the installed entry runs
its main graph, including helper-based completion and repeated or parallel
native work. These operations share the existing workspace controller, capture,
per-occurrence gates and durable admission journal; they start no second engine.
The typed workflow envelope has no subsidiary purpose, correlation key or native
result coordinate. Its optional `native_role` names an existing admitted workspace
role and follows the same exact scoped-selection rules as subsidiary sessions:

```python
workflow = {"intent": intent}
pure = engine.inspect_workflow_pure_v1(workflow=workflow)
if not pure["bound"]:
    raise ValueError(pure.get("diagnostics"))
workflow["expected_pure_identity"] = pure["identity"]
plan = engine.inspect_workflow(workflow=workflow)
if not plan["bound"]:
    raise ValueError(plan.get("diagnostics"))
workflow["expected_identity"] = plan["identity"]
found = engine.lookup_workflow(workflow=workflow)
# A missing lookup alone never authorizes replay of an uncertain start.
run = found["retained"] if found["found"] else engine.start_workflow(workflow=workflow)
status = engine.workflow_status(workflow=workflow, run_id=run["run_id"])
gates = engine.read_workflow_gates(workflow=workflow, run_id=run["run_id"])
result = engine.read_workflow_result(workflow=workflow, run_id=run["run_id"])
```

Both identities are mandatory for start and retained reads. Configured inspection
requires the pure identity and independently compares it before controller startup
and again at controller admission. Current package, configuration, controls,
workflow, inputs, secret references, workspace and original request must agree.
Bound pending graphs retain their ordinary imminent-admission gates.

The original enclosing request ID is the sole admission key. The engine derives
its retained `purpose: workflow` provenance; caller-supplied purpose, correlation,
admission ID and result coordinates reject. Subsidiary operations cannot admit
this envelope. Separately correlated validation/configuration/clarification
sessions keep their original keys and result semantics. Reusing a request with
different bound content rejects. One-shot transport/admission receipts preserve
uncertain starts across dispatcher reopen and controller restart; missing lookup
never permits a replacement start.

When the engine invoker supplies an existing Linux monotonic caller end, the
engine carries that opt-in across asynchronous controller admission separately
from host intent JSON. The private controller socket authenticates the local
owner, and admission binds the control to the exact dispatcher scope. The admitted
snapshot retains the original end and Linux boot identity. Queued execution,
reusable children and explicit resume intersect that end with their existing
limits; controller restart never starts a fresh caller budget. Duplicate starts
return the original attempt without updating its end. An expired or foreign-boot
budget refuses execution and leaves retained evidence available for inspection.
Host JSON cannot supply this control. Invocations without the opt-in retain the
historical controller timeout behavior.

The deterministic `TestDispatcherInstalledOriginalCallerDeadline` component uses
the existing `dispatcher-installed-test` prerequisites and timeout. Its observable
result is an actual generated-host start, helper lifecycle ends no later than the
original caller end, and unchanged original attempt/budget after controller restart.
The focused `TestControllerOriginalCallerDeadline` controls additionally cover
queued expiry, boot mismatch, duplicate calls, cancellation and stale generations.

`lookup_workflow` returns the existing restricted run/package/provenance
projection only after verifying the exact retained binding. `workflow_status`
adds only `version`, `plan_identity`, `terminal` and `succeeded`, alongside that
projection as `workflow`. These booleans describe the original root's engine
lifecycle. They do not establish application completion, review or merge
readiness, or publication authority. Helpers and application SQLite retain those
independent predicates and their evidence. No workflow output, provider text,
snapshot, credential or provider configuration is exposed. Status and original
family gate reads work from owned captured bytes without current configuration
or the old installation; unrelated roots and changed pure identities reject.
The configured-boundary restriction for retained session reads also applies.

Each typed lookup, status or result query compares the original pure capture,
then performs a fresh complete current-engine/source/family verification. Its
original admission, package, inputs, secret references and optional identity
capture deadline must agree. The final family-row fence discards an observation when its checkpoint advances.
Within the same existing bounded caller context, typed public reads can perform
an entirely fresh proof after the original root is claimed or releases its owner,
including a claim followed by job checkpoint progress during the same read,
or a captured reusable descendant, independently journaled ordered descendant,
or original recovery-validation member is admitted. Every new proof rechecks the full
family, current source and policy, and original admission before returning data.
On Linux, remote public reads also carry the HTTP client's existing timeout;
an earlier caller deadline still wins. A read without either bound performs one
observation. Helper capabilities still reject changed physical owners; queries
share no proof with later requests.

`read_workflow_result` uses that same exact `workflow`/`run_id` binding. It adds
`ready` and, only when ready, an `outputs` object to the lifecycle result.
Readiness means that the successful root has finalized and its declared output
values can be read. It never means application completion or grants execution,
gate, reuse or publication authority. For example, persisted `complete: false`
and `provisional: true` remain false and true even when `succeeded` is true.
Running, failed, canceled or unfinished roots expose no outputs. A successful
root without declared outputs has no ready result; missing declared values
reject.

The result contains only persisted values named by the original captured root's
`workflow_call.outputs`. It retains JSON types and persistence redaction,
including nested credential redaction. The engine never reevaluates expressions,
resolves credentials, consults a replacement installation, or accepts caller
selectors for workflows, jobs, steps, output keys or storage paths. The complete
Go response frame, including the envelope and Unicode escaping allowance, must
fit the existing 1 MiB bound at the storage and HTTP boundaries. The Python read
method also checks its actual result frame after JSON decoding, since number
formatting can enlarge it or overflow to a nonfinite value. That refusal raises
`RuntimeError` before returning to developer code and can be caught around the
read. Oversized or nonfinite results reject without truncating or changing
returned values.

### Captured native sessions, results and questions

The installed dispatcher also exposes `inspect_plan`, `lookup_session`,
`start_session`, `session_result` and `read_gates`. These operations use the
shared controller and actual selected runtime. They accept a session intent:

```python
session = {
    "intent": {
        "scope": context["scope"],
        "derived_root": derived_root,
        "derived_digest": engine.package_identity(root=derived_root)["digest"],
        "inputs": {"proposal": "classified nonsecret input"},
    },
    "correlation_key": "assignment-17",
    "purpose": "validation",  # configuration or clarification are also supported
    "result_workflow": "workflows/main.yml",
    "result_job": "validate",
    "result_step": "verdict",
}
plan = engine.inspect_plan(session=session)
if not plan["bound"]:
    raise ValueError(plan.get("diagnostics"))
session["expected_identity"] = plan["identity"]
found = engine.lookup_session(session=session)
# Application admission decides whether a fresh start is appropriate. A missing
# lookup alone does not authorize replay after an uncertain start.
run = found["retained"] if found["found"] else engine.start_session(session=session)
result = engine.session_result(session=session, run_id=run["run_id"])
gates = engine.read_gates(session=session, run_id=run["run_id"])
```

`inspect_plan` independently captures the selected installed workflow and package
closure, workspace `agents.yml`, its declared instruction/bridge files and
available SDK dependency metadata. Configuration assets must have canonical
workspace-relative paths and cannot overlap package paths. The controller
recaptures these bytes and compares its configured engine before returning
selected-role/runtime, `selection_binding: actual-configured-runner`, occurrence
status, declared boundary identity, output-contract identity and admitted
native-policy evidence. Provider configuration, credentials and source bytes
are excluded. A bound identity can contain explicitly pending runtime-dependent
occurrences; it does not assert that an unknown branch was admitted or that a
provider was contacted. Actual effects still pass the shared engine's imminent
admission, preflight, runtime and recovery gates.

The installed `inspect_plan` operation ensures the configured shared controller.
A cold call may create controller state, start its process, recover and resume
already-admitted queued work. Inspection alone admits no new session. The
memory-only `clirunner.InspectPlan` API and standalone `plan-admission` CLI retain
their separate effect-free inspection guarantee.

For cold inspection of another existing entry in the same admitted package,
use the separate versioned `inspect_entry_plan_pure_v1` operation:

```python
evidence = engine.inspect_entry_plan_pure_v1(entry={
    "intent": intent,  # original configuration/preferences invocation scope
    "entry": "dk-pr-fix",  # exact declared skill name, never a workflow path
    "native_role": "configured-codex",  # optional existing workspace role
})
# Optional exact recapture comparison, using this operation's own proof identity:
inspection = {"intent": intent, "entry": "dk-pr-fix",
              "native_role": "configured-codex",
              "expected_identity": evidence["identity"]}
confirmed = engine.inspect_entry_plan_pure_v1(entry=inspection)
```

`intent` has the ordinary `DispatchIntent` wire shape. Its `scope` stays equal to
the original host invocation, including its original skill. `inputs` projects
the proposed target plan's ordinary inputs; `secret_refs` contains references
only. Both full packages, the original host closure, actual workspace `agents.yml`
and its declared assets are independently recaptured. Every original catalog
skill binding must remain unchanged in the derived package. The target must
exist under the same name/path/workflow binding in both catalogs. Foreign
packages, workflow paths, traversal, undeclared entries and catalog rebinding
are rejected. The target's original transitive workflow, native-definition and
declared helper/resource closure must retain identical membership, content and
modes, including declared directories. `target_digest` binds that exact closure
and target binding. Ordinary captured resource specialization outside the target
closure remains supported; for example, a private derived deployment copy may
omit an unused bundled
`agents.yml` template/resource while retaining the complete original catalog
and target workflow closure. Workspace assets still cannot overlap package
paths; their path resolution retains the existing capture semantics.

The response has `version: 1`, `kind: dispatcher-entry-plan-pure-v1`, `identity`,
`status`, `caller_skill`, `caller_digest`, `entry`, `target_digest`,
`catalog_digest` and `plan`. Digests bind the original caller separately from
the selected target, complete captures, configuration, role and proposed inputs.
Paths, credential references, source bytes, prompt and input values stay private.
`plan` is the redacted structural projection with an empty legacy `identity`,
`kind: dispatcher-entry-structural-plan-v1`,
`selection_binding: captured-cross-entry-inspection-only` and
`execution_authority: none`. The outer proof uses a separate identity domain;
it cannot satisfy session or enclosing workflow execution identity comparisons.
No operation switches the original scope or starts the inspected entry.

`status` is `structurally_admitted`, `pending` or `unsupported`. Runtime-dependent
boundaries remain pending when structural binding succeeds. A known structural
rejection remains unsupported even when another boundary is pending.
Missing required root inputs or secret references
remain unsupported with the shared inspector's diagnostic, such as
`unresolved_workflow_inputs` or `missing_secret_reference`. A repository-only
request need not invent a PR or staged runtime request. An unsupported report
can retain an exact inspection identity when classified captures, workspace
configuration and engine build identity are verified; this binds the diagnostic
and captures, never execution readiness. Development, dirty or unrecorded engine
builds retain diagnostic evidence without an outer proof identity.
Classification/identity failures omit that identity, and an expected identity
then rejects. The operation never ensures a controller,
opens controller state, reads credential values, launches helpers/providers or
containers, writes configuration or publishes.

Use the separate versioned `inspect_plan_pure_v1` operation for structural
admission before controller startup:

```python
pure = engine.inspect_plan_pure_v1(session=session)
if not pure["bound"]:
    raise ValueError(pure.get("diagnostics") or pure.get("occurrences"))
session["expected_pure_identity"] = pure["identity"]
# Apply application admission before entering the configured controller lifecycle.
plan = engine.inspect_plan(session=session)
session["expected_identity"] = plan["identity"]
run = engine.start_session(session=session)
```

An optional `session["native_role"]` names an existing native role in the actual
workspace configuration. It applies to both pure and configured inspection and
bound subsidiary execution; omission preserves `agent-runtime` (or its legacy
`codex` default). Definition selection such as `with.agent.select` remains
independent. For example, the same unchanged workspace can inspect an effort
plan under its configured Codex role and run a fixed read-only configuration
leaf under its configured local Claude role. Each plan must pass that role's
literal definition, model, output, tool, grant and budget checks independently.
A successful leaf never supplies another plan or role's capability evidence.

Selection is engine-owned: callers supply only the admitted role name, never
commands, provider flags or credentials. Capture retains original `agents.yml`
bytes and workspace provenance; configured comparison checks the complete
ambient configuration before deriving a private per-run selected configuration.
Concurrent sessions do not mutate the shared runner or workspace default. The
selector is retained in provenance, source capture and one-shot receipts; changing
it or relevant captured configuration behind the same correlation rejects.
Pure inspection does not probe whether a configured executable, SDK or credential
is available; start retains ordinary prerequisites and rejects unavailable roles
before provider dispatch. Typed results expose `selected_role`; new policy
receipts retain `native_role`, tied to the original worker, task attempt and plan
identity. Retained legacy receipts remain readable without the optional field.
This adds no enclosing-workflow start/completion purpose or graph authority.

The pure operation validates the enclosing request scope, original and derived
package identities and host closure, independently captures the same installed
workflow, definitions, exact inputs and workspace configuration, and invokes the
shared memory-only evaluator. It does not call controller `ensure`, open mutable
controller state, resume retained queued work, inspect credentials, probe login
or providers, execute configured commands or helpers, launch containers, claim
tasks or contact a network. This guarantee covers the engine operation; developer
Python remains responsible for its own application effects.

Its `version: 1`, `kind: dispatcher-plan-pure-v1` response reports
`selection_binding: captured-config-only`, `execution_authority: none`, and
runtime/live conformance `not_checked`. It makes no comparison with an actual
configured controller. The safe projection includes original/derived package,
host, request and workspace digests, raw `config_sha256`, and domain-separated
`sources_digest` and `inputs_digest`. Each occurrence retains its status, role
identity, policy and output identity. Where available, `definition_sha256` hashes
the raw definition bytes; `definition_digest` is the shared evaluator's distinct
engine-domain digest. Supported occurrences also expose effective model, effort,
native tools, broker grants, turn controls and formatting-tool requirement.
Source bytes, prompts, input values, absolute source/configuration paths and
credential references or values are excluded. Identity-unverified failures omit
source/configuration identities rather than reconstructing them from rejected
inputs.

Rejected occurrences remain `unadmitted`, with a reason and no whole-plan
identity. Pending occurrences and boundaries stay explicit: `bound: true` can
include `pending: true`, `admitted: false`. A bound pending plan does not admit
unknown future work or grant provider-wide authority. Unverified engine build
metadata also prevents a bound identity. Deterministic fixtures establish these
structural guarantees; they establish no released-engine or live-provider
qualification.

Carry `expected_pure_identity` unchanged through configured inspection and
session start. The installed transport recaptures and compares it before
controller startup; the controller independently repeats the comparison before
adding its actual execution-boundary identity. Package, workflow, definition,
input, configuration, selected runtime/role and grant drift reject before
current-request execution. A mismatch between captured configuration and the
actual controller also rejects explicitly. Configured inspection produces the
separate `expected_identity` used for execution admission; the pure identity
cannot replace it. Existing callers can omit `expected_pure_identity` and retain
the original controller-backed flow. After an uncertain start, use the existing
retained-session reconciliation rules below.

A session retains the original enclosing request provenance. Its separate
admission ID is derived from the enclosing request ID and `correlation_key`.
Different assignments can therefore have independent sessions without replacing
the top-level key. The captured identity binds package/host/source, workspace,
workflow, inputs, secret references, correlation, purpose and result coordinate.
A first start in a fresh dispatcher invocation recaptures and compares before
reconciling the original run. A repeated call for an already-attempted key in the
same invocation is lookup-only: it validates the retained binding without
recapturing installed files or sending another start. Changed bound intent
content rejects; neither reconciliation nor controller restart creates another
run or replenishes the original worker's turns.

Before a start can be sent, the verified engine durably records a private
one-shot transport receipt. The controller also records its admission decision
before preparation. An unknown outcome remains reconciliation-only across host
reopen and controller restart. `lookup_session` returns `{"found": false}` for
absence and performs no start. A retained receipt with no admitted run is a hold,
including after a partial receipt write; another start is rejected. There is no
automatic receipt deletion or retry operation. Preserve `.agent-workflow` while
reconciling these decisions.

`session_result` returns `ready: false` until the selected native occurrence
has a successful retained dispatch and original message. When ready it returns
only that message's validated `structured` value, physical run identity, agent,
admitted definition name/SHA-256, task-attempt/invocation IDs, chosen model and
independent controller-owned native-policy receipt. It does
not expose free text or other workflow outputs. Validation sessions require the
policy receipt. Model-generated `tool_policy` or chosen-model fields inside
`structured` remain application data and cannot supply the independent receipt
or chosen-model evidence. Ambiguous repeated physical occurrences reject;
select a distinct workflow/job/step for the desired result.

`read_gates` returns only the verified session's original run family. Each
record preserves physical/original run IDs, gate/evidence IDs, prompt, payload,
state, history and retained answer. States distinguish `pending`, `accepted`,
`consumed`, `canceled` and `replaced`. Reads neither start clarification work nor
answer a gate. Answer through the existing controller/UI input interface.
Result and gate reads use owned captured bytes and work without the original
source/configuration files; unrelated session/run/request bindings reject.
Standard sessions can be read without a running controller. A session admitted
through an explicitly configured embedding execution boundary requires the same
configured controller for retained reads. Only that controller derives the
boundary identity; Python cannot supply it or recreate boundary authority.
Completed helper checkpoints retain their action contracts and receipts, and
recovery validates them without another helper execute phase.

The existing `DispatchProjection` remains restricted. Ordinary plugin routing
and the original four dispatcher operations retain their behavior. Bound session
task-group overrides and arbitrary controller-action callbacks remain closed;
registered application actions and container/helper boundaries require the
captured-plan engine's corresponding explicit envelope. No operation accepts
provider/session capability claims from Python or grants provider login,
publication or live qualification.
The typed lookup/inspection operations require the journal's expected derived
digest. Missing lookup returns missing and never starts work; a failed or
mismatched start acknowledgement is uncertain and the bridge does not repeat
that start. Reopen must query the original request and reconcile retained
identities. The private bridge is not a durable consumer journal.

Use `status --workspace REPO --request-id ORIGINAL --dispatch-provenance` through
an available verified engine launcher for recovery without the old installation.
This read-only query never ensures a controller, creates/migrates state, starts
workers or reruns host code. Dispatcher snapshots also seal their package identity
through the existing definition-hash mechanism. Startup verifies retained
provenance before recovery/reconciliation/worker initialization; ordinary snapshots
remain compatible. The seal detects inconsistent individual records, not malicious
coordinated rewrites of the database and its hashes.

The consumer owns its durable pre-admission journal,
configuration single writer and uncertain-effect decisions. The protocol must
retain the original request, source and derived-package identities and query the
original request before replay; it must not automatically restage, replenish
budgets, or promise exactly-once external effects. Semantic admission policy
remains consumer-owned.

Developer-owned sources are separate from generated platform output.
Scaffolds include a portable native-agent example, provider configuration
examples in `config/` and scripted fixture source data in `fixtures/`. Imports
receive an empty fixture template that needs cases for the imported behavior.
`add-skill` creates that template at `fixtures/NAME/example.yaml`.
Use `plugin test` to execute the authored fixtures. These commands do not claim
live host activation or provider acceptance.

### Scoped occurrence evidence for application reuse

`engine.inspect_plan_reuse_v1(session=session)` and
`engine.inspect_workflow_reuse_v1(workflow=workflow)` provide an opt-in, cold
projection for application task-reuse analysis. Both enforce the same enclosing
scope and independent installed capture as their pure v1 counterparts. They
never invoke controller callbacks, open state, read credential values, probe a
provider, or execute a configured command. The existing pure/configured APIs and
their identities keep their original wire contracts.

The response has `version: 1`, `kind: dispatcher-plan-reuse-v1`, an unchanged
pure-v1 projection in `provenance`, and separate `occurrences`. Match each
occurrence by its coordinate within that exact provenance. An occurrence's
`version: 1`, `status: admitted` and nonempty `identity` identify resolved,
structurally admitted relevant controls. This is application analysis evidence;
it supplies no execution, recovery, credential-availability or live-conformance
authority. Every start still requires the current exact configured plan identity
and the ordinary engine gates. Enclosing workflow starts also require the exact
pure identity. Subsidiary sessions preserve their optional pure binding; when
`expected_pure_identity` is supplied, the engine recaptures and compares it.

The opaque `runtime_identity` binds the selected resolved provider/profile,
engine build and policy, inherited execution controls, resolved role and task
instruction bytes, effective model/effort/tools/broker grants/turns/output policy,
sandbox/permission controls, and declared authentication and bridge references.
Captured bridge bytes and available SDK metadata are included. Instruction-file
selectors are replaced by their resolved bytes. `workspace_identity` binds the
resolved occurrence workspace. Only digests are returned; references, absolute
paths, instruction/argument text and credential values are excluded.

For a selected admitted skill, `skill_status: admitted` and `skill_identity`
bind its applicable materialized entry and selected resources (content and mode),
profile, arguments, child prompts/resources and resolved controls. They exclude
invocation IDs, occurrence coordinates, the materialization owner, original
capture directory/package roots, and unused source files. Unrelated skill-table
entries and their order do not contribute. `skill_status: none` explicitly
identifies an ordinary native occurrence. Relevant runtime or skill changes
invalidate the combined `identity`; unrelated role/source/input/skill changes,
selection reordering and new enclosing requests leave it stable.

Task prompts, task input values and application dependency/result freshness are
application responsibilities. They are deliberately absent from the scoped
identity; include their relevant semantics in the application's complete reuse
key. The whole configuration, source closure, request and exact plan provenance
remain available separately in `provenance` and must not be discarded for
admission. Do not use global role/selected-skill identities or `controls_digest`
as substitutes for the scoped component: they retain enclosing provenance or
rendered task-input coupling.

Pending and unverified occurrences have explicit `status` values and no reuse
identity. Resolved but unsupported identities use `status: unsupported` with a
reason and no reuse key. In v1, managed-build manifests, uncaptured bridge
identity, unresolved network runtime identity, and native Codex authentication
without an explicit credential-file reference hold this way. Inspection does not
resolve these prerequisites through ambient discovery. Applications must hold
reuse when evidence is missing, pending, unsupported, unverified or outside the
exact current scope; equality alone never proves a task result is reusable.

### Captured component controls

`engine.inspect_component_controls_v1(component=...)` inspects one direct native
step reachable from the original caller's workflow in both captured packages.
Use it when a helper supplies a later task's inputs at runtime, but the consumer
can independently establish the selected component and its control inputs:

```python
selection = {
    "intent": intent,  # retain the exact original invocation scope
    "component": "workflows/native.yml",  # canonical captured workflow path
    "job": "initial", "step": 1,  # one-based step position
    "inputs_classification": "nonsecret",
    "inputs": {"mode": "initial", "definition": "reviewer", "turns": 3},
    "original_component_file_sha256": expected_original_file_sha256,
    "derived_component_file_sha256": expected_derived_file_sha256,
    # Optional existing workspace role, independent of definition selection:
    "native_role": "configured-codex",
}
evidence = engine.inspect_component_controls_v1(component=selection)
# Optional exact recapture comparison, only in this proof domain:
selection["expected_identity"] = evidence["identity"]
confirmed = engine.inspect_component_controls_v1(component=selection)
```

The caller supplies independently expected full original and derived package
digests in the ordinary `intent`, and independently expected component **file**
SHA-256 values in the fields above. Both real roots are recaptured through normal
installed-package validation. The original scope and host closure stay fixed,
and the complete public skill catalog must be unchanged. A newly computed caller
digest cannot replace the bridge's existing scope. No inline YAML, public
binding synthesis or caller capability report is accepted. Declared source
membership, bytes and modes remain bound by the full package digests.

A legitimate captured derivative may contain supplied-skill specialization.
The response reports original and derived component file hashes and computed
transitive `original_closure_digest` and `derived_closure_digest` separately.
Those closure identities bind the engine's captured membership; they are not
claims that the consumer independently attested the transitive closures. This
proof describes controls of the selected captured derivative. It does not prove
that specialization preserved application semantics, that the original dynamic
task occurred, or that helper output selected this definition. The consumer's
trusted admission/materialization path must establish the expected derivative
and independently bind task ID to exact definition, assignment and turns.
The cross-entry pure API's original/derived strict closure-equality rule remains
unchanged.

The control input map is separate from the enclosing intent's inputs.
`inputs_classification: nonsecret` classifies both maps. Inputs must be plain,
bounded JSON data, owned before encoding or skill-reference resolution; Go
custom marshalers, credential-shaped material and unclassified data are rejected.
Workflow declaration defaults and types use the production input resolver.
Required execution-only values such as prompt or claim may be omitted because
this proof returns `task_payload: not_validated`. No placeholder payload is used.
Every input reference in job/step guards and native controls must resolve;
runtime results, missing nested fields and unknown guards remain held. Guards
use production expression semantics after bounded reference validation (32 KiB
per expression, 512 nodes, depth 64; control values: 4096 nodes, depth 64).
This operation does not execute helper jobs to obtain missing data.

V1 supports a direct `agent/run` step with a captured definition or finite
definition catalog, static/input-resolved execution controls, output contract,
and an admitted captured supplied skill. The same production native/runtime
admission checks apply, including all catalog members, selected role, tools,
turn ceiling and output policy. Supplied skill directories must already belong
to the captured derivative. Every selected skill argument/resource/child control
that affects its instructions must resolve; unavailable assignment-dependent
arguments are held. Iteration, repeat, job containers, reuse, conversations and
sequence/parallel component shapes are unsupported. Selecting a direct component
does not recursively inspect child workflow invocations or establish parent
dependency readiness.

The response has `version: 1`, `kind: dispatcher-component-controls-v1`,
`status`, optional `reason` and `identity`, redacted `provenance`, selected
definition/output digests, runtime/role, effective controls and optional `scoped`
reuse evidence. Status is `controls_admitted`, `pending`, `inactive` or
`unsupported`. Only `controls_admitted` has an admitted scoped key. Provenance
separately binds original/derived packages and component sources, unchanged
catalog, original caller/host/request/workspace, captured configuration, sources
and inputs. Paths, source bytes, argument text, task values and credential
references are not returned. Dirty/unverified builds provide no outer identity.
The opaque outer identity belongs to this operation's separate domain;
`execution_authority: none` is unconditional. Neither the outer identity nor
the scoped identity can satisfy configured/pure execution identity comparisons.

Scoped equality is only the relevant controls part of an application reuse key.
Actual prompt, assignment, task payload, prior successful evidence, dependency
and source freshness, and final application admission remain consumer duties.
This API validates neither whole-workflow admission nor native-skill adherence.
It never ensures a controller, opens state, reads credential values, executes
configured commands/helpers/providers, launches containers or publishes.

## Build a portable marketplace

```sh
agent-workflow plugin build --target codex,claude --output ./dist/example ./example-plugin
```

The output directory must not exist, and its parent must exist. Both targets must
be declared in `plugin.yaml`; use `--target codex` or `--target claude` for one
host. The command captures and validates the declared source closure once. It
does not execute fixtures, install tools, download an engine, contact providers,
log in or publish.

The output contains `NAME/`, an installable marketplace with
`plugins/NAME/`, the portable root manifest and requested native manifests.
Codex uses `NAME/.agents/plugins/marketplace.json`; Claude Code uses
`NAME/.claude-plugin/marketplace.json`. Both catalogs reference the same plugin
and canonical `skills/SKILL/SKILL.md` identities. `NAME-VERSION.zip` contains that
entire marketplace directory. `SHA256SUMS` covers the ZIP, build report and every
marketplace file. `build.json` records requested targets, supported engine
platforms, minimum Python version, exact engine version, source provenance digest
and final runtime package digest. It stays outside the
runtime payload to avoid a self-referential digest.

Generated skills combine developer instructions with shared engine invocation and
durable recovery guidance. Canonical source skills receive the guidance directly.
For a source at another path, the generated entrypoint explicitly requires reading
the original instruction file before invoking the engine. Original files outside
`skills/` stay at their declared paths, including when workflows use them as
helpers. Original files within `skills/` become `workflow-instructions.md` beside
their declared resources so hosts do not discover additional skills. A conflicting
`workflow-instructions.md` fails the build. Original bytes and relative resource
context are preserved. Developer instructions describe the workflow; generated
guidance delegates execution to `plugin run` rather than asking the host to
interpret workflow YAML.

A source inside `skills/` cannot also be a required workflow helper or explicit
resource: generating its host entrypoint would replace required bytes. This
includes helpers declared through a directory or `.`. Build validation rejects
that overlap before creating output. Move the instruction source outside
`skills/` and update its descriptor binding and any helper references; its exact
bytes then remain available at the declared path.

Only declared resources, discovered workflow/YAML-agent dependencies and named
generated assets are shipped. Config examples and fixtures are omitted unless
explicitly declared. Generated paths are reserved, and additional unbound
`skills/**/SKILL.md` files fail rather than silently extending host discovery.
All output paths share runtime containment, Unicode/case collision and the
complete 4096-path limit. The 32-MiB content limit applies to the runtime payload;
the distribution also contains its ZIP and reports. Paths containing line breaks
are rejected because the checksum file uses one entry per line. Accepted paths
keep their spelling.

Directories and executable files use mode 0755; other files use 0644. ZIP members
are sorted with fixed 1980-01-01 timestamps and explicit Unix modes. Identical
captured sources and target sets produce identical artifacts, independently of
target argument order, source timestamps, installation path and host umask.
Extractors must preserve the ZIP's Unix executable modes. Linux and macOS are
supported bootstrap platforms; this does not claim Windows runtime support or
live host/provider acceptance. The generated compatibility file pins the official
engine repository/workflow and an exact X.Y.Z engine release; prerelease/build
engine versions fail before output is created. Third-party plugin versions remain
independent. The built-in instruction-only release plugin keeps its separate
five-skill inventory, licensing, version coupling and certification gates.

## Packaged execution

Run a selected binding against a separate target workspace:

```sh
agent-workflow plugin run --plugin-root ./example-plugin --workspace /path/to/repo --request-id review-42 --input count=2 --input 'label="001"' --secret-env token=REVIEW_TOKEN example-plugin
```

Flags precede SKILL. Inputs use the existing run parser: a complete JSON value
keeps its type and number precision; other text is a string. Quote numeric-looking
strings as JSON strings. Secret flags retain environment references, not values.
Packaged execution requires a request ID and the durable workspace controller.
The running engine must exactly match `engine-version`.

Admission captures the validated declared closure once, before request-ID
comparison. Its versioned digest covers exact descriptor, SKILL, workflow, agent
and resource bytes, original permissions and declared empty directories. Another
fresh launch with the same request ID must capture identical bytes and match all
other request fields. Changed or missing installations fail that fresh launch.
For a lost acknowledgement, use `agent-workflow status --workspace REPO
--request-id ID` without a run positional argument. This read-only lookup returns
the original run; ordinary `resume --workspace REPO RUN` then uses its retained
binding, definitions, runtime settings, effects and turn allowances. Recovery
does not reselect the package or replenish budgets.
If recovery starts a controller from retained runtime settings, that controller
accepts recovery operations only. Stop it and start normally with reviewed current
workspace configuration before admitting fresh work.

`${{ package.root }}` names the verified retained resource tree for this run;
`package.name`, `package.version` and `package.digest` expose its admitted identity.
Relative workflow and agent references resolve inside that tree. Commands and
provider sessions still work in the target workspace. Concurrent packages have
private execution contexts. Retained files are read-only (0444, or 0555 if any
source execute bit was set), and directories are 0555; the manifest preserves
original modes separately. Resource paths must be canonical relative UTF-8 paths.
To support Linux/macOS materialization, admission conservatively rejects names
that collide after Unicode canonical normalization and full case folding,
including inferred parent directories, while preserving accepted spellings.
The complete tree is limited to 4096 files/directories, excluding only its root,
and 32 MiB of file content. This does not claim Windows runtime support.

Reusable children retain references to the same package assets. SQLite backup
contains snapshots and asset references, not external asset bytes; recovery
requires those bytes or the recovery bundle. Missing or corrupt retained assets
fail before execution. Existing uncertain-effect acknowledgements still apply.

For mutable helper ledgers, leases and artifacts outside the checkout, declare
workflow-level [`persistent-state`](CONTAINER_WORKFLOWS.md#persistent-package-state)
resources. Each symbolic resource is private to the package and target workspace;
the engine selects the host directory and binds the declared container target
read-write. Include these external application records in the operator backup
alongside the engine recovery bundle. Package assets remain immutable.

Runtime configuration, credentials and authority belong to the target workspace's
`agents.yml`. The examples are templates only: no target configuration is created
or changed. A host target does not select an execution provider. Claude SDK
execution requires a separately installed locked bridge and an explicit token or
API-key environment reference. No login or credential refresh occurs implicitly.

Agent definitions use the shared engine YAML contract: required `name`,
`description` and `instructions`, optional `model`, `reasoning-effort`, and the
narrower `tool-policy: read-only`. Read-only native tasks use the supported local
Claude SDK profile and retain an exact tool-grant receipt for later verifier
steps; arbitrary tool grants and provider overrides remain forbidden. Unsupported
runtime combinations reject admission. See [native task policy](AGENT_TASKS.md).
New
source admissions reject Codex TOML and Claude Markdown with conversion guidance.
Use `agent-workflow agent convert --from codex|claude --input FILE --output FILE.yaml`
offline; review omitted options and required workspace runtime-policy changes.
Repeat `--acknowledge-loss FIELD` for each explicitly accepted omission. Conversion
preserves instruction text and compatible metadata, never runs imported hooks,
and never overwrites source or existing output. Historical admitted snapshots
retain their original bytes and runtime bindings without source migration.

## Shared verified bootstrap

Builders can call `plugins.BootstrapFiles(exactEngineVersion)` to obtain fresh
`scripts/engine_bootstrap.py` and `compatibility.json` bytes. Copy the maintained
script unchanged. A package-relative Python entrypoint sets
`sys.dont_write_bytecode = True` before import and calls
`engine_bootstrap.main(Path(__file__).resolve().parents[1], argv)`. Host plugin
versions may differ from the engine version. Generated/remapped instructions or
normalized modes change output identity: compute the final runtime package digest
from its actual files, independently of source provenance.

The invocation contract is `check`, `ensure`, and `exec -- ENGINE ARGS...`.
`check` reports an already verified cache; `ensure` obtains the exact tagged
official release and verifies digest, repository/workflow provenance and build
identity before atomic cache publication; `exec` uses that cache offline. There
is no latest lookup or PATH-engine fallback. Explicit local candidate archives
require their expected SHA-256 and use a separate cache. Python 3.11+ and GitHub
CLI are prerequisites; authentication remains explicit.

Claude SDK setup is an explicit `ensure --claude-bridge` operation with Node 22+
and npm installed. It copies the verified locked bridge sources to a separate
writable cache and invokes the engine's locked setup with lifecycle scripts
disabled. The returned `claude_bridge` path can be used in reviewed target
workspace configuration. Subsequent setup verifies the retained bridge receipt;
it never mutates the verified engine distribution, selects a provider, writes
workspace configuration, installs provider CLIs or refreshes login implicitly.

## Structural checks and deterministic fixtures

```sh
agent-workflow plugin check --json ./example-plugin
agent-workflow plugin test --json ./example-plugin
```

Flags precede DIR. `check` captures the same declared closure as `build`, then
validates the generated distribution plan for the descriptor's supported hosts.
It checks metadata, references, workflow contracts, YAML definitions, containment,
portable resource names, generated-path collisions and package limits. It writes
no output and executes no developer commands, helpers, setup or host discovery.
`build` requires this same structural validation; it does not require behavioral
fixtures to pass.

Both commands return a nonzero exit status on failure. Text and schema-version 1
JSON reports share diagnostics with `code`, affected `file`, optional fixture
`case`, and actionable `reason`. `package.invalid` identifies structural failure;
`fixture.invalid` identifies incomplete or invalid fixture data; `fixture.failed`
identifies a failed behavioral assertion or an unsupported/unconfigured boundary.
JSON fixture reports identify their evidence as `fixture-control-flow`, and include
observed states, outputs, operation transcripts and remaining worker turns.

Author YAML files anywhere below `fixtures/`; every bound skill requires at least
one case. File/case names must be unique across the suite. Empty imported templates
fail until their behavior is authored. Unknown keys, aliases, YAML merges,
unsupported schema versions, ambiguous responses and unused responses fail. A
file is limited to 1 MiB, a suite to 100 cases and 256 YAML files, and a case to
1000 responses and 128 controls. A case has ten seconds; the complete execution suite has two minutes.
Cleanup cancels workers and waits up to two seconds for shutdown before removing
case-owned disposable state. A shutdown timeout fails the fixture; it does not
establish that every worker joined before removal.

Versions, call selectors and count assertions require YAML integers; fractional
or quoted numeric values fail. Inputs, results, evidence, receipts, answers and
expected outputs must be JSON representable, including nested values. Invalid
UTF-8 strings or mapping keys and nonfinite numbers fail fixture validation before
any case executes.

```yaml
schema-version: 1
cases:
  - name: success
    skill: example-plugin
    runtime: claude-sdk
    inputs: {task: Say hello}
    operations:
      - uses: agent/run
        prompt: Say hello
        result: {text: Hello}
    expect:
      state: succeeded
      outputs: {result: Hello}
      invocation-count: 1
      worker-remaining: [31]
      sessions: 1
```

The engine's existing YAML interpreter resolves inputs, expressions, branches,
reusable children, lifecycle handlers, retries, output contracts, durable gates
and recovery. Fixtures supply boundary data; they do not interpret workflow YAML.
States use actual engine names: `succeeded`, `failed`, `skipped`, `canceled`,
`needs_attention`, `waiting` or `interrupted`. The early scaffold spelling
`completed` was provisional and is rejected. For an admission failure such as a
missing required input, omit `state` and set `expect.error` to an expected error
substring. `expect.invocation-count` is always required, including zero.

Cases may supply `secrets: {github_token: synthetic-fixture-token}` for workflows
with required secrets. Names and values must be nonempty YAML strings; null,
numeric, boolean and environment-reference objects are rejected. Use fake values
only. The runner passes these exact fixture-authored bindings through ordinary
admission and reusable-workflow secret forwarding, and supplies them again after
reopen/resume. Durable snapshots retain required names, not secret literals.
No environment variable, credential store, login or service supplies a missing
binding. Missing parent or forwarded child secrets fail through normal engine
validation before their effects execute. YAML parser/type diagnostics omit
offending source values and alias names, retaining safe error categories and
available line numbers even when parsing fails before secret collection. Other
fixture diagnostics and invocation transcripts redact supplied values after
assertions. Expect `[REDACTED]` where the engine has already redacted an output
or error. Synthetic bindings establish deterministic control flow only, without
credential or publication access proof.

Runtime selection accepts `codex-app-server` (the default) or `claude-sdk`. These
are synthetic, credential-free configurations with real native definition and
option validation. They never inspect `agents.yml`, provider executables, login,
credentials, host settings or MCP connectors. New TOML/Markdown definitions still
fail with conversion guidance. Existing offline converter and retained-snapshot
engine tests remain distinct from fixture control-flow assertions. Runtime
fixtures cannot establish SDK/host acceptance or full managed feature parity.

Read-only native definitions require an explicit synthetic policy profile. A
case with `runtime: claude-sdk` may set
`native-policy-profile: fixture-local-claude-read-only-v1`. This fixture-only
profile models the local Claude runtime with an exact empty native-tool ceiling;
it never loads an SDK, executable, host configuration or credential. Other
providers, profiles and nonempty native-tool grants are not admitted. Production
policy admission and provider enforcement remain separate from this synthetic
boundary. Ordinary definitions keep the existing native option validation.

A successful read-only native turn must script its controller receipt separately
from the model's `result`, for example:

```yaml
runtime: claude-sdk
native-policy-profile: fixture-local-claude-read-only-v1
operations:
  - uses: agent/run
    result: {text: '{"verdict":"pass"}'}
    task-policy:
      grant: {mode: read-only, provider: claude-sdk, profile: fixture-local-claude-read-only-v1, native-tools: []}
      agent: current
      invocation-id: current
      session: current
      formatting-tool: true
```

`current` binds those three identity fields to the original controller worker,
invocation and returned session. Literal identities allow rejection tests for
foreign receipts. The engine adds the durable task-attempt ID; an optional
literal `task-attempt-id` can test a foreign attempt. The grant and
`formatting-tool` flag are explicit assertions: `true` is required when the task
has an output schema, and `false` otherwise. Read-only output contracts still
require `repair-attempts: 0`. A successful turn without a receipt fails the
engine's existing checks. A failed scripted turn may omit its receipt; the engine
retains the original error without fabricating a verified `tool_policy` output.
Every provided receipt must still match the admitted grant, original identities
and formatting flag. Model output named `tool_policy` cannot substitute for this
receipt. Native transcripts include the invocation and admitted grant, while
workflow `tool_policy` outputs hold the engine-verified receipt. Reopening the
store retains the synthetic profile and original session; changing current
runtime configuration cannot widen them.
These receipts establish deterministic contract and recovery behavior, not live
provider policy enforcement.

### Supplied-skill fixture evidence

A workflow with a declared `type: skill` input and `with.skill` needs an explicit
synthetic `skill-profile` in each fixture case. Select
`fixture-local-claude-skill-v1` with `runtime: claude-sdk`, or
`fixture-local-codex-skill-v1` with `runtime: codex-app-server` (the default).
These names identify deterministic fixture behavior, not certified provider
profiles. Set the selected YAML agent's `model` explicitly; fixtures never invent
one. Both profiles reject children, reasoning effort and additional authority.
The Codex profile also rejects nonempty skill arguments. Container execution and
host/provider discovery remain unavailable.

For example, a workflow can declare and select one supplied directory:

```yaml
on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}
jobs:
  main:
    steps:
      - uses: agent/run
        with:
          agent: agents/task.yaml # Include an explicit model in this definition.
          prompt: Work.
          skill: {input: selected, arguments: exact, evidence: {invocation: required}}
```

The directory below must be an explicitly supplied absolute local directory with
a portable `SKILL.md`. Its frontmatter and selected bytes use normal engine
admission and durable asset storage. Script observations separately from results:

```yaml
schema-version: 1
cases:
  - name: selected
    skill: example-plugin
    runtime: claude-sdk
    skill-profile: fixture-local-claude-skill-v1
    inputs: {selected: {directory: /absolute/path/to/synthetic-skill}}
    operations:
      - uses: agent/run
        result: {text: Done}
        skill-events:
          - {key: original-call, kind: invocation, session: current, call-id: call-1, name: probe, arguments: exact, raw: {fixture: invocation}}
          - {key: original-result, kind: result, session: current, call-id: call-1, name: probe, arguments: exact, raw: {fixture: result}}
    expect: {state: succeeded, invocation-count: 1, sessions: 1}
```

Here the supplied skill's metadata name is `probe`. `skill-events` is an ordered,
bounded list of typed `invocation`, `result` or `consumption` observations on
`agent/run` execute responses. Identity fields require YAML strings and `raw`
requires an explicit mapping with YAML string keys at every depth and JSON
scalar types. Numbers must keep their exact numeric value when converted to
JSON; rounding from integer overflow or decimal conversion rejects before
case execution.
Unknown keys, null entries and unsupported kinds also reject.
Only `session: current` binds to the controller's original retained session.
Names, arguments and call/turn IDs stay as authored; literal foreign identities
can exercise rejection. Raw JSON values and object keys are preserved, rather
than YAML formatting or numeric spelling. Raw `current` strings are unchanged.

An explicit consumption observation can replace the invocation/result pair:

```yaml
skill-events:
  - {key: original-consumption, kind: consumption, session: current, turn-id: turn-1, name: probe, arguments: exact, body-sha256: retained-entry, raw: {fixture: consumption}}
```

`body-sha256: retained-entry` reads and hashes the verified run-owned entry and
checks its manifest. It never reopens the caller's original skill directory.
A literal hash can exercise mismatched-byte rejection. No observation is added
implicitly: result text, an unmatched call, missing evidence or a foreign
session/name/argument/hash cannot complete a selected skill. Worker rejection
cancels the remaining scripted observations.

Reports keep `evidence: fixture-control-flow`. Their `skills` summaries come from
stored workers and include original worker/session/plan identity, the synthetic
profile, source digest, retained observation count and evidence completeness.
They do not expose raw observation bodies or imply live-provider acceptance.
Synthetic secret values are rejected in skill sources/evidence and redacted
from returned summaries and diagnostics. Native read-only tasks reject supplied
skills before dispatch. Their separate synthetic profile requires its typed
task-policy receipt; selected-skill events and model output cannot supply or
widen that native tool grant.

Supplied inputs can also select an explicit local package by its captured digest:

```yaml
inputs:
  selected:
    package:
      root: /absolute/path/to/synthetic-plugin
      digest: <captured-package-sha256>
      skill: probe
```

Resolution uses normal package capture and validates the exact digest, selected
skill and resource containment. It does not fetch a registry or read host plugin
installations. A digest mismatch, relative root, unknown skill, symbolic link in
the captured entries, or resource outside the selected skill directory rejects
admission before a worker turn. The absolute package root may itself be a symbolic
link.
A selected resource must exist within the admitted skill; traversal paths reject.

Reusable workflows and agent catalogs use the interpreter's original captured
inputs and definitions. Each selected occurrence keeps its own source, model,
arguments, plan and session; ordinary siblings and unselected iterations receive
no skill or skill evidence. Reopening before the first selected occurrence uses
the retained original bytes even when input directories, package roots and source
workflow definitions have been removed. Later gate/reopen/continuation controls
keep the original session, evidence and remaining turn allowance. Changing current
runtime configuration cannot replace the retained synthetic profile, and resuming
completed work cannot consume another scripted response. Fixture controls never
delete caller-owned sources; source-removal tests use disposable Go test inputs.
Storage rejects manifest mutations without changing original records; the
unchanged admitted fixture can still recover normally. Retained-byte, profile,
plan, occurrence, session and evidence corruption must reject recovery before
claiming another turn. Occurrence, session and evidence integrity checks also run
while an input gate remains unanswered.

### Scripted retained-resource child fixtures

The non-child profiles above still reject delegation. A case can explicitly choose
`skill-profile: fixture-local-claude-one-read-child-v1` with `runtime: claude-sdk`
and model `claude-sonnet-4-6` for one foreground Read child. Declare the child in
`with.skill.children`, require it in `evidence.children`, and pin `model: inherit`,
`max-turns: 2`, `max-calls: 1`, `background: false`, `tools: [Read]` and retained
resources within the parent's resource subset. This synthetic profile resolves
high effort and a Read ceiling; it grants no broker tools or provider execution.
Native read-only tasks remain incompatible with supplied skills.

After explicit parent `skill-events`, `skill-child-events` is an ordered list of
exactly one of these mapping variants per item:

- `authorize`: an original permit observation with the parent assistant Agent call
  in `parent-message` and its original PreToolUse envelope in `raw`. This calls the
  actual durable authorization callback before any child observation or read.
- `observe`: an original start/stop, task, message, result/failed_result or parent
  terminal observation. A permit cannot use this variant. Script the original
  child/parent call edges, full ordered assistant output, matching stop/result
  text, task lifecycle and resolved controls; a summary cannot complete them.
- `retained-read`: `{resource: reference.txt, observation: <child user message>}`.
  The observation contains one original tool_result for a previously observed
  Read ID, with no authored content. Its Read call names that relative retained
  resource. The fixture reads and hashes the admitted immutable file, rejects
  symlinks/traversal/drift, and fills that single result's content with actual
  UTF-8 bytes (at most64KiB). Exactly one retained read is required. Ordinary
  `observe` messages cannot supply authored Read results.

Child observation fields are `key`, `kind`, `session`, `parent-call-id`, optional
`child-id`, `name`, `type`, `raw`, and optional `parent-message`. All identities
are explicit strings; raw mappings must preserve exact JSON values at admission.
Only `session: current`, `raw.session_id: current` and `parent-message.session_id:
current` bind the original session. Names, types, model, prompts, call/child IDs,
foreground controls and other raw data stay literal. Unknown/null/coerced variants
and oversized evidence reject; callback cancellation stops the remaining script.

The observed parent terminal must contain complete parent `usage`, exact
`modelUsage` and `total_cost_usd`. Accounting uses the real worker usage journal;
missing/conflicting totals retain known charges and the original child hold.
Reserved usage/provider/model/session metadata comes only from that terminal;
authored `result` fields cannot supply it. Business text remains separate from
full original child output evidence. One parent dispatch consumes one real child
permit/tool row; reopening completed work cannot authorize or dispatch again.
This is deterministic fixture evidence, not a claim that a native child ran.
A later parent turn uses exactly one `terminal: {session: current, raw: <result>}`
child event, with no parent skill events or replayed child observations. This
requires the complete original child ledger and same retained session; it emits
no permit, lifecycle or child completion. Its raw result supplies that turn's
parent usage plus cumulative modelUsage and cost. Original80/15/$0.000465 then
96/18/$0.000558 retains the latter total and charges only16/3/$0.000093 for the
continuation. Replaying an original durable receipt deduplicates under its original
invocation identity; older totals supplied as a new turn conflict with highwater.
The result requires `subtype: success` and boolean `is_error: false`; failed or
malformed terminals still retain observed known charges and an incomplete hold.

The real controller can reconcile a lost local completion write only for its
original running message, full retained lifecycle/output and complete original
accounting. Failed originals and later uncertain turns keep their holds; an older
successful child cannot authorize another dispatch or heal a later turn.

Supported operation ports are `agent/run`, `command/run`, the controller effects
(`workspace/create`, `workspace/snapshot`, `workspace/integrate`, `git/commit`,
`github/pr`), explicitly declared registered actions, `action-v1` helpers and
`docker://<authored-image>` steps. Commands record rendered
argv, working directory, environment and JSON stdin; they never spawn. Their
scripted result uses `stdout`, `stderr` and integer `exit_code` (defaults are empty
streams and zero). A nonzero exit code fails the command. Other results are maps
of engine outputs; `error` supplies an operation failure, including partial output.
Native responses can select the exact rendered `prompt` and configured `role`.
Command/action responses can select `job` and `step`. `call` is a one-based count
for that `uses` and `phase`; repeated otherwise-identical responses require it.
Exactly one unused response must match each operation. An unexpected operation
fails the fixture even if the case expects the resulting workflow failure.

Container jobs and Docker steps use scripted boundary responses. Admission checks
the complete loaded closure, including children and handlers, and validates
container declarations, helper input/output schemas and explicit effects without
discovering Docker, images or guardians. Job-container commands use `command/run`;
Docker steps use their exact authored `docker://<image>` string. Image defaults,
entrypoints and helper executables are not discovered or executed. Fixture
results establish control flow and contracts; test helper implementations
separately. Conversations, retained live container implementations and
network/container execution policies remain unsupported. Recovery applies the
same boundary before completed-operation shortcuts. No unconfigured boundary
falls back to a real provider, process, container or service.

Structured helpers use `action-v1` for job commands or the authored `docker://`
string for Docker steps. The workflow supplies their input/output schemas and
`read_only` or `external_mutation` effect, so no fixture `actions` entry is needed.
Their phases are `bindings`, `execute`, `validate_checkpoint` and `reconcile`;
`validate_checkpoint` succeeds unless its response sets `error`. `result` supplies
bindings in the bindings phase and schema-checked output in execute/reconcile.
As with registered actions, reconciliation uses `outcome` and proof in `evidence`.
Only execute phases count toward `invocation-count`; every phase records its
job, step, phase call count, rendered helper input and effect. A retained
checkpoint requires explicit binding and validation responses on resume:

```yaml
operations:
  - {uses: action-v1, job: main, step: helper, phase: bindings, call: 1, result: {target: fixture}}
  - {uses: action-v1, job: main, step: helper, phase: execute, result: {value: done}}
  - {uses: action-v1, job: main, step: helper, phase: bindings, call: 2, result: {target: fixture}}
  - {uses: action-v1, job: main, step: helper, phase: validate_checkpoint}
controls:
  - {action: reopen}
  - {action: resume, expect-state: succeeded, invocation-count: 1}
```

This example requires the helper's output schema to accept `{value: done}`.
All responses must be configured, including read-only recovery phases.

Registered actions require an explicit `actions` map from action name to
`read_only` or `external_mutation`. Their implementation consists solely of
scripted `bindings`, `execute`, `validate` and `reconcile` phases; no application
handler is loaded. The real action journal retains contracts, operation keys,
bindings, output, `evidence` and `receipt`. Recovery requires its own explicit
binding/validation responses; a reconciliation response supplies `outcome` and
proof in `evidence`. Only `execute` phases count as invocations. Checkpoints,
validation and reconciliation remain visible separately in the transcript.

Controls run after the initial engine result, in declaration order:

```yaml
controls:
  - {action: answer, step: approval, evidence: stale, value: {approved: true}, expect-error: stale, invocation-count: 1}
  - {action: interrupt, invocation-count: 1}
  - {action: reopen, invocation-count: 1}
  - {action: configure-runtime, runtime: claude-sdk}
  - {action: answer, step: approval, value: {approved: true}}
  - {action: resume, expect-state: succeeded, invocation-count: 2}
  - {action: reopen, invocation-count: 2}
  - {action: resume, expect-state: succeeded, invocation-count: 2}
```

`answer` targets one durable gate by step ID; `evidence: current` (the default)
uses its retained evidence ID. Explicit evidence, `answer-id`, and JSON `value`
can exercise stale, duplicate or invalid answers. `interrupt` uses the engine's
durable input interruption. `reopen` stops workers, closes/reopens the same SQLite
state, recovers it and restarts fixture workers. `resume` uses the existing retry
guards; `retry: true` is an explicit uncertain-effect acknowledgement.
`configure-runtime` changes current configuration only: resume and worker dispatch
must still use admitted Roles. Controls can assert `expect-error`, `expect-state`
and `invocation-count`. Final `worker-remaining` checks consumed allowances;
`sessions` counts distinct retained identities at the final state. The fixture
port remembers each worker's created session and rejects a subsequent turn that
omits or changes it, including after reopening state. Transcripts record both
the requested and returned session; recovery tests compare these and worker IDs
across turns. Definitions, package assets and runtime snapshots must remain
unchanged throughout execution and recovery.

Fixture success establishes deterministic workflow control flow. It does not test
helper implementation correctness, model activation quality, native host
activation, real provider behavior or publication access. Those require separate
tests and separately authorized acceptance procedures.

A credential-free CI recipe can exercise both developer commands against the
starter project, alongside normal Go tests:

```sh
set -eu
plugin_ci_tmp="$(mktemp -d)"
trap 'rm -rf "$plugin_ci_tmp"' EXIT
go build -o "$plugin_ci_tmp/agent-workflow" ./cmd/agent-workflow
(cd "$plugin_ci_tmp" && ./agent-workflow plugin init example-plugin)
"$plugin_ci_tmp/agent-workflow" plugin check --json "$plugin_ci_tmp/example-plugin"
"$plugin_ci_tmp/agent-workflow" plugin test --json "$plugin_ci_tmp/example-plugin"
```

For your own project, run the same `check` and `test` commands on its source
directory before `build`. Engine tests cover legacy snapshots without rewriting
original definition bytes/hashes or runtime bindings; new source fixtures always
use the canonical admission contract.

## Built-in rollout and acceptance boundary

The built-in instruction-only plugin uses the shared bootstrap and generic
archive functions through its dedicated release profile. It preserves setup,
build-workflow, run-workflow and report-bug and adds convert-agent. Codex and
Claude manifests/catalogs discover those same five identities. Repository
LICENSE/NOTICE bytes, exact engine/plugin release coupling and the pinned Codex
profile remain required. Unlike a workflow project, these instruction-only
skills have no invented workflow bindings or plugin.yaml descriptor.

The built-in launcher defaults to its Codex prerequisite profile. Use
`check --host claude`, `ensure --host claude` and `exec --host claude -- ...` on a
Claude host. Explicit `ensure --host claude --claude-bridge` prepares the writable
locked SDK cache. Host selection is independent of workspace `agent-runtime`.
For offline native definition conversion, `check --cached-only` and
`exec --cached-only -- agent convert ...` reuse a verified exact-release receipt,
manifest binding, build and tree without gh/Codex discovery or installation.
This route rejects other engine commands, ensure, bridge setup and candidate
caches; it never falls back to a PATH engine or provider login.

Native host/model acceptance must be requested separately with explicit host,
version, credential route, disposable workspace and bounded run allowance. Inspect
native discovery of all five built-in skills, clarification and complete-plan
approval before attempted edits, exact generated artifacts, local installation,
authorized execution and same-run recovery. The existing Codex driver in
[conformance/plugin](../conformance/plugin/README.md) remains opt-in; it does not
certify Claude host activation. For Claude, use a separately authorized native
session and retain discovery, tool traces, provider/runtime identity and artifacts.
Fixture or helper results cannot substitute for those observations.

Full cross-host support can be declared only after every stage of #127 meets its
exit criteria and the applicable native acceptance is observed. Full managed
runtime parity remains #134. Browser plugin authoring integration, current-session
workflow interpretation and automatic publication remain outside this rollout.
The sole release publication path remains release.yml with all automated
prerequisites, protected pre-release provider phases, same-run signed evidence,
release-certification and retained successful artifacts unchanged.

### Native Claude high effort

Native definitions can declare `reasoning-effort: high` with the pinned local
Claude SDK 0.3.334, CLI 2.1.334 and canonical `claude-sonnet-4-6` model. The engine
retains profile `claude-sdk@0.3.334/cli-2.1.334/sonnet46-native-high-v1` internally.
Every catalog member must pass admission, including unselected high definitions.
Use `output.repair-attempts: 0`; supplied skills, child flows, read-only policy
composition, other effort values and model aliases are outside this profile.
Configured tools, broker grants, authentication and turn ceilings are preserved.

Before every original prompt the bridge checks the exact CLI, blocking hooks,
model capability and applied high effort through the guarded pinned runtime
`getSettings()` boundary. Missing or mismatched readback refuses the prompt.
Tool and Stop hooks must retain high effort and the original session. A successful
native session result adds only the optional typed `effort` receipt, bound to its
definition, worker, invocation, task attempt and session fingerprint. Raw SDK
settings and hooks are excluded; application outputs cannot supply this receipt.
Absent effort retains its existing contract. This capability does not certify
organization cap enforcement or live provider/workflow conformance.

Authenticated native dependency delivery reads
--------------------------------------------

`get_current_native_dependency_v2` accepts exactly `{"operation":"get_current_native_dependency_v2"}`. It selects the same unique successful committed native occurrence from the current physical helper's captured direct `needs` as v1. It accepts no caller path, run, selector or retry controls. Nested, reusable and foreach dependency traversal remains unsupported. V1's operation, evidence and behavior are unchanged.

V2 retains v1's association fields and uses `version: 2`, `kind: helper-native-dependency-v2` and `execution_authority: none`. `selected_attempt_id` equals the physical `attempt_id`; `message_owner_attempt_id` equals the original message's `task_attempt_id`. A recovery alias must point to an earlier original attempt at the same physical source coordinate with the same retained dispatch. Its historical status is preserved. The selected successful report's `structured_sha256` retains its existing meaning. No result or provider session contents are exposed.

The reader requires exact equality between the selected dispatch and its durable message's Prompt, Input and Output before emitting these SHA-256 digests. Each prefix below includes one final NUL byte:

| Field | Prefix | Following bytes |
| --- | --- | --- |
| `prompt_sha256` | `helper-native-dependency-prompt-v2` | Exact UTF-8 retained dispatch Prompt, including the original output-contract instruction appended by the engine; no JSON quoting and no appended typed input |
| `input_sha256` | `helper-native-dependency-task-input-v2` | `encoding/json.Marshal` of the retained Input, preserving original JSON numbers; absent input encodes `null` |
| `output_sha256` | `helper-native-dependency-output-contract-v2` | `encoding/json.Marshal` of the retained typed `AgentOutputContract`; absent output encodes `null` |

The output contract's exported JSON fields are ordered `format`, `schema`, `repair_attempts`, each with `omitempty`; the private compiled patterns are excluded. Map keys use Go's JSON ordering. For example the original zero-repair object contract is `{"format":"json","schema":{"type":"object"}}`, with no `repair_attempts` field. These digest domains are distinct from v1's full internal dispatch-input digest.

`message` contains the actual durable `sequence`, `generation` and `status`. Message generation belongs to its historical admission and can differ from the current runtime owner after recovery. `worker` contains current `task_turns`, `remaining_turns` and `status`, alongside the original session fingerprint. Remaining turns are a current allowance that can include child allocations; they are not per-message before/after consumption evidence. No consumed, uncertainty reconciliation, acceptance or reuse authority is inferred. The reader preserves independent before/after checks of the selected attempt, worker and all messages, plus the current source, admission and ownership fence. Every call reads afresh.

Authenticated ordinary continuation observation
----------------------------------------------

`get_current_native_continuation_v1` accepts exactly
`{"operation":"get_current_native_continuation_v1"}`. This separate read is for
an admitted `check_prepare` action whose flat input is the original
`plan`, `claim`, `agent`, `round`, `publication` table. It works during execute,
reconcile and checkpoint validation. Bindings cannot borrow an attempt that has
not been admitted. The operation accepts no worker, run, path, message, round or
source selector and grants no dispatch, reopening, retry or budget authority.

The reader derives the current physical reusable child and captured parent
repeat. The parent's agent binding must be exactly
`${{ needs.<producer>.outputs.agent }}`, with that producer in its declared
needs and both calls targeting the same captured native workflow. Its committed
initial native occurrence independently selects the worker. The unique flat
native dependent of the current prepare job must use `inputs.agent`, the same
turn ceiling and the same output contract. Earlier messages must belong to that
initial occurrence or earlier canonical iterations of the same parent repeat.
Application plan and claim values are comparisons, never worker authority.
Ordinary captured definitions and catalogs are supported; selected skills,
repairs, ordered replacements, ambiguous producers and failed-provider retry
history are outside this reader's scope.

The response is a closed `version: 1`, `kind: helper-native-continuation-v1`,
`execution_authority: none` envelope:

| Field | Meaning |
| --- | --- |
| `current_run`, `capture_identity` | Actual current helper identity and original native source capture identity. |
| `parent` | Captured parent `workflow`, physical `run_id`, reusable `job_id` and actual repeat `iteration`. |
| `producer`, `continuation` | Original initial and future current-child native coordinates: `workflow`, physical `run_id`, `job_id`, `step_id`, flat native `iteration`. These are distinct from the parent repeat number. |
| `agent`, `role`, `session_fingerprint` | Independently selected original worker, runtime role and SHA-256 session fingerprint; no raw session ID. |
| `definition_sha256`, `definition_identity` | SHA-256 of original definition bytes and the existing full admitted definition identity. |
| `delivery` | Actual configured `model`, `effort`, `turns`, preserved across the whole admitted history. |
| `output_contract_sha256` | The existing dependency-v2 output-contract digest, also present on every message fact. |
| `native_effort_profile`, `native_policy_identity` | Original compatibility profile and existing policy hash; empty strings when absent. |
| `applied_effort`, `applied_policy` | Optional latest controller-bound effort/policy receipts, independently validated against that actual message and worker. Provider or helper output cannot supply them. |
| `original`, `latest`, `messages` | Initial, latest and complete bounded ordered history of authenticated message facts. |
| `worker` | CURRENT `task_turns`, `remaining_turns`, `status`; remaining includes child allocations and is not a per-message consumption calculation. |
| `usage` | Existing `UsageSummary` for this worker's actual messages, preserving null counters, completeness and overflow. Missing usage is unknown, never zero. |
| `uncertainty` | Durable `active`, `uncertain`, `failure_class` facts. Active, uncertain, failed, closed or exhausted observations are refused, so successful reads report false, false and an empty string. |

Each message fact contains `selected_attempt_id`, `message_owner_attempt_id`,
`invocation_id`, durable `sequence`, historical `generation`, `status`,
`operation_digest`, `dispatch_input_digest`, `structured_sha256`,
`prompt_sha256`, `input_sha256`, `output_sha256`. These digest domains and exact
JSON encodings are unchanged from native-dependency v1/v2 above. Recovery aliases
retain both physical IDs and may belong to an older generation. No raw task
input, prompt, report, credential or provider session is returned.

Every request independently verifies the complete original family, installed
and current engine/source policy at entry and again before return. Private
verified checkpoint bytes supply associations; a final single SQL observation
compares family links, admission, owner/generation, helper/native attempts,
worker, all messages and relevant usage rows. A change refuses the read, without
public-observation retries. Bounds remain 4096 retained rows, 64 MiB of owned
journal data and a 1 MiB response, clipped by the original helper context.

This observation is not a lease. The subsequent existing `agent/run` remains
responsible for atomic dispatch and allowance debit. The reader never reopens
a closed worker or restores allowance.

During resumed execution, the engine can prepare the original closed session
immediately before a durably admitted `check_prepare` helper executes. This
requires the exact captured five-field continuation shape and pending source
edge described above, the retained original caller deadline, a current active
owner, and successful native messages from a prior generation. Both retained
`task_completed` recovery and a cached committed producer use this same entry
point. Bindings, checkpoint validation and public reads cannot reopen sessions.

Preparation validates the actual closed worker against the complete source and
message history, refreshes installed/current policy, then checks the expected
family, helper, worker, messages, usage, admission and owner in the same SQL
transaction as reopening. Existing mailbox, invocation cleanup, managed-native
hold and permanently closed-handle guards still apply. Active, uncertain,
failed, exhausted or changed sessions are refused. Closed status becomes idle; an absent legacy session-owner field is bound to
the same original worker by the existing reopen path. The provider session,
original message, turn allowance, remaining turns and caller end are preserved. The helper's independent idle-session read and the eventual
native dispatch checks still run afterward. This lifecycle has deterministic
interpreter coverage; it does not qualify live providers or a packaged workflow.

Authenticated selected continuation observation
----------------------------------------------

`get_current_selected_native_continuation_v1` accepts exactly
`{"operation":"get_current_selected_native_continuation_v1"}`. The ordinary
operation above continues to refuse selected workers. This separate operation
uses the same captured parent repeat and original worker. It accepts the actual
`check_prepare` helper, or the corresponding captured `native_accept` helper
whose declared results bind the current native step. Callers cannot select a
worker, message, source, round or observation mode.

The response has `version: 1`, `kind: helper-selected-native-continuation-v1`
and `execution_authority: none`. Its `continuation` member retains the ordinary
continuation schema and complete ordered message history. Before preparation,
the history ends before the current turn and the worker must be idle with at
least one remaining turn. At acceptance, the history includes the completed
current turn; a safe idle or closed worker with zero remaining turns can be
observed. This grants no further turn or reopening authority.

The additional `skill`, `evidence`, `children`, `native_policy` and `uncertainty`
members authenticate the original selected session. Every committed dispatch
must retain the same selected skill, binding, occurrence, resources, arguments,
tools and child contract. `evidence.basis` is `original-selected-session`: its
ledger is the current cumulative ledger of that original session, while its
message identity remains the original first message. Later valid observations
may extend the ledger. Original child permits and terminal proofs remain bound
to their original invocation; continuation does not create another child
allowance or invent another consumption event. Each parent turn must still
settle its own required usage accounting. Missing counters stay unknown.

Both fresh family/source/policy proofs and the final ownership/admission/frame
fence also cover the selected occurrence and child rows. Active, uncertain,
incomplete, foreign or changed evidence is refused under the same journal and
response bounds. Returned evidence is detached from internal state. During
resumed execution, the existing source-derived preparation can reopen a safe
closed selected session only with this complete selected proof, historical
messages and the same original caller end. All existing pending-mailbox,
invocation, tool, ownership and remaining-turn guards still apply.
