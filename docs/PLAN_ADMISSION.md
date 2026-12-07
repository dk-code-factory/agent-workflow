# Native plan structural evidence

Captured source ownership is separate from execution permission. The library's
`NativePlanCapture` owns detached classified bytes and normalized inputs; its
record/restore primitives recompute source identity and return detached views.
They do not attest an engine or enable a run. Private engine-bound retention
also recomputes admission against actual build metadata and policy. Explicit
bound execution compares a client identity with the actual capture, then repeats
complete retained-source verification before execution and recovery effects.
The inspection command remains read-only and grants no execution authority.

`clirunner.InspectPlan` accepts a version-1 `PlanAdmissionRequest` containing a
configuration reference, workflow reference, declared workspace identity and
captured `PlanSource` artifacts. It uses supplied memory only. It does not read
files, credentials, installation settings or controller state, invoke configured
commands or callbacks, discover packages, start providers, or probe runtimes.

Every artifact and the workspace identity must be explicitly classified
`nonsecret`. The classification is a source-data assertion, not a capability
claim. Secret or unclassified inputs produce an unadmitted report without
content digests. Do not label secret-bearing artifacts nonsecret: no static
parser can identify every unknown password in arbitrary instruction text.
Credential values belong outside this request; configuration uses symbolic
credential references. Unsafe credential-bearing endpoint declarations fail
without source echoes or hashes. Diagnostics are fixed codes.

The report describes structural support independently of runtime availability.
Role prerequisites remain `unverified`; captured bridge bytes or a matching SDK
package version do not verify an installed runtime or available credentials.
`runtime_profile` identifies the engine's pinned structural adapter, not an
installation. Local runtime availability and live conformance remain
`not_checked`. Missing runtime captures do not reject an otherwise supported
structural profile. Execution retains its ordinary SDK, executable and credential
checks. Configuration declarations and unsupported role controls still fail
structural validation. Configured roles are independent candidates; each
actual native occurrence follows the configuration's existing `agent-runtime`
selector, defaulting to `codex`, unless the request supplies `native_role`. This
optional bounded configured name selects exactly one existing native role for
every occurrence in that capture. It does not select an agent definition,
rewrite captured configuration, accept provider settings, or combine candidates'
grants. Unknown and non-native roles reject with
`unsupported_selected_native_role`; incompatible literal controls remain
unadmitted. Availability stays an ordinary execution prerequisite. A selected read-only task reports its exact
native-tool intersection and empty broker grant. Development/unrecorded or dirty engine builds have unverified engine identity
and cannot receive role/occurrence/whole-plan bindings. The public API only uses
engine-owned injected build metadata; it accepts no client build overrides.
Business output cannot create this evidence. `execution_authority` is always `none`.

Instruction expansion shares the file loader's resource and aggregate checks.
Repeated references count toward a 32 MiB config-wide expanded-text budget,
including separators, before text allocation. Static payload checks share the
production prompt/message fallback and exact encoded-input bound. Absolute
definition paths and retained dynamic step-definition bindings remain unadmitted.

Native controls can use fully supplied captured input expressions for prompt,
typed input, model, workspace and turns. Production rendering preserves object,
array and exact numeric values, defaults and interpolation; substitution runs
once, so expression-looking text inside supplied JSON remains data. Output
contracts stay static. Turn evidence uses the same integer/default/ceiling rules
as actual worker admission. Definition, catalog and selected-skill policy checks
still use the configured provider; unsupported Claude reasoning effort and
incompatible skill/profile controls reject before target dispatch.
Checklists remain unsupported even when a supported sibling control, such as
the model, requires a runtime result. Pending evidence cannot suppress the
independent rejection of a declared unsupported control.
Control construction uses lexical key order and one request-wide allowance.
An unresolved runtime control stays pending while independently resolvable
siblings are still checked and charged; it cannot hide an over-budget sibling
or reset the allowance for later occurrences. Known siblings also pass their
ordinary semantic checks before pending evidence is returned: a runtime model
cannot conceal an already-resolved fractional, zero or overflowing turns value.

`selected_role`, `selected_runtime` and `role_selection` explicitly identify the
configured role serving every occurrence. Omitted selection reports
`configured-default-for-all-occurrences`; an explicit `native_role` reports
`explicit-configured-role-for-all-occurrences`. Both the raw configuration and
exact selection are retained and bound. `InspectPlanRuntime` exposes that
selection before workflow/catalog admission. The runner method of the same name
also compares the exact captured config with the actual configured runner;
`selection_binding: actual-configured-runner` records that comparison. A config
or workspace mismatch returns unverified selection. Neither runtime-selection
method creates a whole-plan identity or checks runtime availability.

Existing static definitions, selected skills, reusable calls and catalog choices
remain supported without an envelope. Explicit version-1 `envelope` declarations
add packages, request keys, secret references, registered Go action manifests,
commands, shared containers, structured helpers, durable questions and pending
conditional/iterated/runtime-result occurrences. Package skill references,
conversations, reusable-callee step-definition reuse, network-runtime captures,
managed-build capture and external MCP catalog discovery remain outside this
bounded contract. Engine-owned broker schemas can be bound without discovery;
configured roles retain independent exact grants and never combine authority.

`bound` means the captured source/configuration envelope has an identity.
`admitted` means every described native occurrence is already resolved and
structurally admitted. Runtime-dependent occurrences have `status: pending`;
declared non-native boundaries, including supported secret-reference mappings,
have `status: pending_execution_admission`.
`pending` records either case. An envelope identity never admits an unknown
branch or invokes a helper. The actual imminent occurrence must pass ordinary
engine execution admission against the same captured source and configured role.

Selected skills use `inputs_classification: nonsecret`, a JSON `inputs` object
and `skills` entries with `input` and `prefix`. Each entry input must be declared
`type: skill`; its directory reference is an identity only. The prefix selects
captured source entries below that canonical relative directory. No directory
is opened, even when its declared absolute path does not exist. Portable
`SKILL.md` metadata derives the skill name, and the engine derives its exact
source digest. Clients cannot submit an admission profile or capability digest.
For example, `skills: [{input: selected, prefix: captures/review}]` associates
`inputs.selected` with `captures/review/SKILL.md` and captured resources below it.

The same resource projection, synthetic plugin manifest, invocation text,
output and child-control construction serve inspection and execution. Arguments
and child text can reference declared inputs through the existing restricted
input-expression rules. Exact selected-role admission then assigns the actual
profile; read-only task policy, repairs and unsupported children or grants
remain rejected. `selected_skill` reports the binding, profile, retained resource
identities, effective child controls and continuation requirement. Each occurrence
carries a `binding_ref`; `skill_bindings` stores complete binding headers and
membership bitsets against one interned asset-entry table. Hydration recovers
the exact sorted manifest, including content digests and modes. Repeated and
aliased selections retain one captured byte set and share immutable evidence;
occurrence controls and hydrated manifests remain detached. Different resource
projections also use bitsets rather than repeating full entry arrays. These
report references are comparison data and never execution authority. Argument
and child text use digests rather than echoes. A default sibling has no selected
binding. Run-owner fields are storage metadata and remain absent in inspection.

Selected-text construction has a separate request-wide 32 MiB materialization
allowance. It charges prospective rendered bytes, authored cache keys and fixed
cache metadata before construction, including declared-workspace path joins.
Repeated text under the same immutable input context reuses rendered strings
without another charge; invocation structs, resources and child controls remain
independent. Different resolved input/callee contexts use separate caches under
the same request allowance. Equal completed strings can share immutable storage;
new constructions remain charged even when interning finds an equal string.
An occurrence that cannot reserve its construction has reason
`skill_text_materialization_limit`. This accounting bounds selected-text
materialization, not process RSS or all plan memory. Individual rendered skill
controls retain their existing 64 KiB limit. Both inspection and execution admit
authored workspace text with this rule before joining the declared base. Report
construction reuses the admitted selected workspace for role-scope checks without
joining it again.

Reusable workflow closure uses production parsing, validation, canonical
workspace-relative references and workflow-call input/default/type rules.
Caller inputs can forward typed objects, numbers and declared-input expressions
through the actual expression renderer. One separate request-wide 32 MiB weighted
allowance accounts for derived-input construction and traversal across root and
callee defaults, reusable arguments and catalog selectors. It charges 64 units
per visited/constructed value, checked declaration and container slot,
authored/map-key/string bytes,
temporary formatted text and
final interpolation bytes. Borrowed strings count as traversal work; this is not
an RSS bound. Containers reserve their slots before allocation, complete clone
weights are reserved before copying, and interpolated output is measured with
the shared formatter rules before formatting. Cancellation is checked inside
the actual rendering, default and clone traversals. Exhaustion produces the
fixed `input_materialization_limit` reason without an admitted occurrence.
Steps/needs/session/secret references
and unknown inputs remain unresolved. Calls cannot introduce new skill sources:
forwarded values must exactly identify an entry input's immutable captured
binding, with the same resource-availability and ambiguity rules as execution.
An explicit envelope permits secret forwarding as `inherit` or whole named
`secrets.<name>` references. It records only environment-variable reference
names and alias mappings; inspection never reads or substitutes their values.
Literal and derived secret-map expressions remain rejected.
Bounded input/default validation and map construction use lexical key order, including early failures, so rejected
calls spend a deterministic amount before later occurrences. Ordinary execution
keeps its existing traversal. Key-order scratch is covered by prospective slot
or declaration reservation, with cancellation during collection and ordering.

Every literal catalog member is parsed and admitted against the exact selected
role before the selected occurrence can be admitted. Unsupported or missing
unselected members reject the binding too; a sibling's tools or profile cannot
expand the selected role. The report records `catalog_selection` and the exact
selected definition/model. Coordinates retain every reusable-call ancestor and
physical lifecycle/step position. Called named outputs use the callee's schema
scope. Closure depth/count, call expansion and cancellation are bounded; any
unsupported occurrence suppresses the binding; an explicitly pending occurrence
can retain only its declared envelope identity.

Declared inputs must contain bounded plain JSON values. Custom Go JSON
marshalers, excessive depth/size, secret/unclassified inputs and common
credential-literal forms are rejected before any public source identities.
The guard checks decoded strings and map keys before JSON escaping, including
declared inputs after workflow defaults are resolved, and captured source paths.
This conservative literal guard does not discover every possible secret and does
not replace the explicit nonsecret contract. Execution retains its own
configured-credential checks, durable storage and native preflight.

Identities use the fixed policy revision, domain-separated SHA256 over canonical
JSON, sorted role/source ordering, exact nonsecret source content/modes and
resolved occurrence controls. The manifest includes every supplied artifact;
changing even an unused captured artifact conservatively invalidates role and
whole-plan identities. Exact config and definition bytes, the selected config
reference and resolved nonsecret role controls (including captured instruction
text) remain bound. Credential references are never resolved to credential values
for identity. These identities are comparison evidence, not signatures or
permission tokens.
Execution independently binds and revalidates its actual retained capture before
effects; submitted reports are never trusted as execution authority.

Occurrence turn evidence uses the standard engine's `DefaultWorkerLimits` capped
by the selected role, through the same pure ceiling rule as worker admission.
`worker_policy: standard-engine-defaults` identifies this envelope; `turns` is the
effective defaulted budget and `turn_ceiling` is its effective maximum. Custom
worker-manager policies are outside this request and remain unverified; this
report cannot authorize execution under an unspecified custom policy.

Workspace scope checks share the runner's pure containment predicate. Inspection
applies it to declared paths, rejecting lexical siblings and traversal outside
the role scope without reading the filesystem. Runtime still resolves realpaths
before applying that predicate: a structural result does not verify existence,
symlink targets or filesystem access. Absolute instruction references map only
inside the declared captured workspace, including the root workspace `/`.

The inspection CLI is dispatched before ordinary workspace/configuration or
controller startup:

```sh
agent-workflow plan-admission --request request.json
agent-workflow plan-admission --request - < request.json
```

The file is an explicit captured `PlanAdmissionRequest`, not a workflow filename
or a previously returned report. Only that request file is opened; referenced
source paths are memory identities. Stdin consumes the document through EOF;
cancellation closes the active request descriptor and joins its cleanup
callback. The command emits one schema-v1 JSON report and exits nonzero when the request
has no bound envelope. A successfully bound pending envelope exits zero while
retaining `admitted: false` and `pending: true`. Default/development, unknown and dirty engine builds
remain unadmitted. `--help` prints static usage without inspecting a request.

Wire field names are exact. Source entries have the library's existing shape
`{"classification":"nonsecret","input":{"Path":"agents.yml","Mode":420,"Data":"..."}}`.
`Path`, `Mode` and `Data` are capitalized because they are the existing
`AssetInput` JSON fields; `Mode` is numeric permission bits and `Data` is standard
base64-encoded source bytes. Inputs retain their case-sensitive names and exact
JSON numbers. Sources and inputs still obey the library's classification and
decoded-content bounds.

Transport additionally limits the wire document to 64 MiB, nesting to 80 levels
and tokens to 1,048,576. It rejects unknown or duplicate fields, field-name case
aliases, trailing JSON/garbage, malformed types, invalid UTF-8 and invalid byte
encodings.
Errors use fixed codes/messages without echoing source text, request paths,
flag values or decoder errors. A report, submitted capability field or supplied
build identity cannot authorize execution. No bound run, controller admission
or retained-execution route is enabled by this command.


Explicit bound execution uses separate commands:

```sh
agent-workflow run-plan --request request.json --identity SHA256 --state DIR
agent-workflow resume-plan --identity SHA256 --state DIR RUN_ID
```

The identity is the expected comparison value from inspection of the exact same
request by the same recorded clean engine. `run-plan` re-captures with actual
engine metadata and rejects stale identity, configuration selection, role,
default, selected-skill, catalog or source bytes before state admission. It does
not accept report JSON. `resume-plan` restores owned comparison inputs and
checks that identity before runtime setup. Neither route loads replacement
workflow or role files from the current workspace. The declared workspace still
needs the ordinary runtime's filesystem access, executable, SDK and credential
prerequisites. No optional SDK installer, registry or runtime capsule is required
or activated by this protocol.

`Run` and `Prepare` accept an explicit `NativePlanExecution` capture; they obtain
the actual configured engine's pure comparisons before pinning, source loading,
discovery or preflight. Runtime prerequisites then run normally. The supported
bound envelope has four parallel slots and the standard worker-manager limits;
custom manager limits, event payloads and arbitrary caller metadata remain
rejected before effects. Package/request/secret/action identities must exactly
match an explicit captured envelope. Opaque controller actions remain closed.
Unused ambient controller admission/factory callbacks are preserved and never
invoked for an envelope whose source declares no controller actions; registered
Go actions use their explicit actual registry manifests instead.
Complete declared role/configuration fields are preserved and compared, including
unused roles; no field is cleared to force equality. Configured authentication
references remain symbolic until ordinary runtime admission.

Installed host dispatchers expose the same binding through the dedicated
[enclosing-workflow operations](PLUGIN_AUTHORING.md#bound-enclosing-workflows).
Those operations use the workspace controller and original request journal;
`run-plan` remains a separate standalone execution owner. Restricted enclosing
root status does not export workflow outputs or establish application completion.

Fresh envelopes require the actual engine's separate
`NativePlanAdmissionVerifier.VerifyNativePlanAdmission` comparison. It checks
the expected identity and complete source/configuration/role/execution controls
before runtime setup or asset staging. The store's once-installed verifier must
independently accept that same initial comparison; a new executor cannot replace
its policy. This initial gate has no physical witness or runtime helper contract
yet and grants no retained authority. Embedding engines without this gate reject
fresh envelopes. Retained verification still requires the independently owned
occurrence witness and complete runtime contracts before reuse or effects.

Before durable admission, the engine installs the exact root plan marker and
retains source and comparison records in the existing owned `AssetBundle` v1
contract. Child invocations inherit that root binding, actual call coordinate,
input and selected-skill identities. Successful cached children and continuing
children pass the same family verification before reuse. Recovery validates the
entire retained family before queue mutation, secret resolution, factories,
claims or provider work, and repeats verification at execution boundaries.
The current executor's effect workspace must equal the captured workspace before
Resume or retry, even when the store verifier was installed by an earlier
executor copy and the runner still has its original separate workspace.
The current runner's configuration, selected runtime, tools and grants must also
agree before queue admission or role restoration; restoring captured roles
cannot erase an incompatible replacement runner's configuration.
Missing root or child markers, orphaned ownership/call coordinates, changed
controls and corrupted source/reference bundles fail closed. A family is treated
as historical only when its descendants and owned reference evidence also have
no bound markers. Ordinary legacy snapshots and saved definitions retain their
existing behavior.

Only the bound snapshot version uses a compact definition projection. Complete
admitted definitions, including source, resolved model and native policy, have
canonical content references; immutable text is interned separately so control
variants do not duplicate large shared instruction/source strings. Hydration
creates independent definition structs and mutable policies. Selected skill
bindings in steps and catalog/callee admissions use the same compact asset table
and exact manifest references rather than repeating complete entry arrays.
Hydrated occurrence headers and controls are detached; asset consumers, control
hashes and ordinary worker JSON receive the full verified manifest. The bound
executor retains compact views during admission as well as storage. Selected
invocation text, child/resource text and pinned workspace/model values in With
also reference the existing immutable text table. Bound admission has one
construction owner with separate immutable-input contexts for root and called
invocations; concurrent construction is serialized without holding that lock
across runtime preflight or storage. Ordinary unbound admission stays unchanged.
Actual-engine
verification compares their full source-derived values. Missing, conflicting,
unused or noncanonical references are rejected before execution. The actual
compact graph is checked before JSON encoding against a 256 MiB conservative
encoded-size allowance and 1,048,576 definition/skill-binding references. These storage
materialization errors are separate from structural support; no limit is placed
on the hypothetical expanded copies of repeated definition text. Source,
workflow, output and cancellation bounds remain in force. Legacy version-1
snapshot encoding and hashes are unchanged. Existing worker records retain their
own format and the existing limit of 64 total workers per run; this protocol does
not change aggregate historical-worker loading.

Within one checkpoint decode, successful strict version-2 wire decoding and
hydration supplies private provenance for those exact snapshot bytes. The later
strict checkpoint gate reuses that work only when its owned bytes match. Record
validation still precedes that gate, and canonical record/snapshot comparisons,
markers and owner/generation/origin checks still follow it. Legacy decoding keeps
its existing acceptance rules. Every later database read, family member, asset,
engine comparison and recovery boundary performs its own required verification.

The deterministic differential tests compare decoded values and exact errors
with the preceding checkpoint and snapshot decoders, including malformed mixed
record/snapshot inputs, aliases, escaped duplicates, nulls, depth, precise numbers
and compact-table corruption. To compare the two codec implementations on
identical prebuilt wire cases, run:

```sh
GOMAXPROCS=2 go test ./pkg/workflows -run '^$' \
  -bench '^BenchmarkCheckpointDecoder$' -benchmem -benchtime=200ms -count=5
```

The cases cover version-1 and version-2 small and repeated 64-step definitions,
including a 256 KiB run output. The original decoder remains test-only. Compare
allocation counts and timing ranges across repetitions on the same Go version
and host; this benchmark establishes no complete-workflow time or provider
conformance result.


## Explicit orchestration envelope and retained occurrences

Retained-family verification performs only owned reads and pure configured-engine
comparisons, including inline ordinary-command output and action-v1 input/output
schema validation, package-envelope asset comparison, selected and forwarded
skill projection, skill text/workspace construction, catalog rendering and task
output revalidation. An interrupted comparison preserves `context.Canceled` or
`context.DeadlineExceeded` through storage, runner verification and action
recovery. Fresh verification can retry without declaring evidence drift or
dispatching work. Malformed data and actual binding/source/evidence mismatches
retain the fixed `invalid_retained_native_plan` denial. An independent failure
joined with interruption also retains that denial; an ended context cannot clear
an observed mismatch. A nonpending task denial already collected during
inspection also survives a later interruption; unresolved pending values alone
do not establish integrity failure. Cancellation after a potentially mutating
handler starts remains uncertain under ordinary action recovery.

The optional request field has this shape (identities and paths below are
illustrative):

```json
{
  "envelope": {
    "version": 1,
    "request_id": "consumer-operation-1",
    "secret_refs": {"github_token": "GITHUB_TOKEN_REFERENCE"},
    "package": {
      "binding": {
        "version": 1, "name": "consumer", "package_version": "1",
        "engine_version": "0.2.20", "skill": "task",
        "workflow": "workflows/main.yml", "digest": "<exact-package-SHA256>"
      },
      "paths": ["workflows/main.yml", "workflows/helper.yml", "helpers/action.py"]
    }
  }
}
```

The optional `envelope.capacity_profile` accepts only `single-slot-v1`.
Omission preserves the historical four-slot scheduler and its serialized capture
bytes. The selected profile binds the capture and retained selection; it does
not change worker limits, task turns, child allowances, tools, secrets or caller
deadlines. Actual snapshots expose the resolved scheduler size in `parallel`.

The executor checks the captured choice before admission and during current,
installed and resumed verification. Every configured scheduler/worker channel
must have the selected size and share the same channel and `Capacity` object.
An explicit four-slot pool refuses a one-slot capture, and a default capture
refuses a one-slot pool. Missing infrastructure may realize the captured choice;
existing pools are never replaced to fit it. `run-plan` and `resume-plan` derive
their isolated pool from the actual fresh or retained capture. Ordinary unbound
execution keeps its existing capacity behavior.

Package paths select exact supplied capture entries. The engine recomputes the
existing package asset identity; missing bytes, changed modes or stale digest
reject. `binding.assets` is absent before owned staging. Dispatcher provenance,
when present, remains part of the immutable package/request binding. Helper
files always come from retained captured bytes, including during fresh runtime
preflight; mutable workspace files cannot replace them.

`application_actions` maps action names to complete `ActionContract` manifests
from the embedding application's registry. Their implementation/schema/effect
fingerprints must match the real registry before effects and during recovery.
A manifest describes a boundary and cannot supply an action implementation.
Structured `action-v1` helpers retain ordinary input/output schemas, declared
effects, exact pinned container/image/guardian/helper identities and the existing
read-only bindings/checkpoint/reconciliation requirements. No synthetic helper
result substitutes for those checks in real execution.

A configured embedding execution boundary can expose
`NativePlanBoundaryIdentity() string`. Its exact nonsecret identity must match
`envelope.boundary_identity` on admission, inspection through the actual host,
recovery and before effects. The controller derives this field from its actual
boundary; a dispatcher cannot install a boundary through JSON. Standard runtime
execution omits this field.

After source admission and ordinary runtime preflight, each actual physical
invocation retains a small independent owned `native-occurrence.json` asset.
It binds the run/origin/workflow and a canonical digest of the complete nonsecret
snapshot: typed inputs, ancestry, role/configuration, request/package bindings,
secret references/aliases, effective controls and pinned helper/action identities.
The snapshot carries the actual inputs; the witness carries only their bound
snapshot digest. Reopening verifies the witness's files and independent journal
links as well as the captured source projection. Runtime-derived implementation
fields are compared through this witness and their existing runtime/helper
recovery checks, rather than being accepted as authored source.
For container command policies, retained comparison derives the same effective
UID/GID defaults as ordinary admission. Omitted identities are not compared to
the pinned pointers as if those were authored changes. Different effective
identities still reject; pure inspection does not probe a container runtime.

Native source restoration retains its first verified owned payload bytes, then
independently reopens and hashes every regular payload before returning them.
The final ownership, manifest, path, mode and root observations still apply;
timestamp equality never replaces the second content digest. Unsupported
metadata hosts retain the original independent reader. No bytes or successful
verification survive the observation.

Each family verification freshly restores the shared source and comparison
record, then prepares one source-derived envelope projection, including helper
manifests, for that pass. Every member still has independent owned journal links,
witness bytes, actual role/control comparisons and snapshot checks. This reuse
ends with that verification; later Loads recheck the shared bytes and prepare a
fresh projection. Ordered-child recovery reads each pertinent
family parent/job admission journal once through its primary-key prefix, without
scanning unrelated families or jobs.

The initial classification may retain private decoded checkpoints within that
observation, bounded to 4096 rows and 64 MiB of encoded row bytes. The member
pass still selects every row again and compares its complete record, snapshot,
generation, owner and origin. Changed rows decode afresh; unchanged entries are
consumed once before verifier callbacks can retain aliases. Exceeding either
retention bound clears this optimization and uses independent full decoding.
No checkpoint or verification result survives the observation.

An imminent declared step performs one fresh complete family verification under
both the installed policy and current executor/engine. That read restores the
capture once and supplies it to both comparisons; Resume can use that same
verified input before role restoration. An identical engine shares its prepared
projection only within the read while both executor boundary checks remain.
The leaf dispatcher does not repeat the declared step's family read. Lifecycle
children perform their own fresh check at each later effect boundary. No
verification result authorizes a later step: source/witness/journal corruption
and current-engine changes are checked again before the next effect.

Native dispatch separately compares the imminent resolved occurrence against
the current runner's complete captured configuration, selected runtime role,
grants, model and workspace controls. This partial check reads only the config
and instruction resources from the immutable capture; it does not recapture
unrelated source buffers. The complete owned-family check still runs freshly
at each declared or lifecycle effect, and neither comparison caches successful
admission across effects. Capture identity and detached selection views provide
comparison data without exporting mutable source aliases or granting authority.

Reusable children must match a captured source edge and original physical
coordinate. Ordered items additionally require the exact committed iteration
admission and immutable plan input. Unknown items/branches cannot be inferred by
inspection or recovery. Imminent native dispatch uses shared role/model/output,
workspace, turn, tool-policy and grant admission after actual expression
rendering. Completed work reuses its original witness; uncertain work retains
its existing attempt identity and acknowledgement/reconciliation requirements.
Durable input continuation keeps the same occurrence and does not re-run a
completed producer. Completed-helper validation receives a separate bound,
read-only validation occurrence while preserving the original helper receipt.

These fixtures establish deterministic contracts only. They make no released
engine, provider/login, network containment or publication conformance claim.

## Authenticated helper component reads

An active structured helper can inspect one captured component through the
authenticated task-state capability. The existing
`inspect_component_controls_v1` operation rejects selected skills. The separate
`inspect_selected_component_controls_v1` operation reads selected skills only
from the original retained capture. Both requests have the same closed shape:

```json
{
  "operation": "inspect_selected_component_controls_v1",
  "component": {
    "workflow": "./native.yml",
    "job": "assessment",
    "step": 1,
    "inputs_classification": "nonsecret",
    "inputs": {}
  }
}
```

Supply the component's complete original nonsecret inputs in `inputs`. No source,
skill, identity or path authority can be added to this request. The selected
operation requires every captured skill reference to match its original resolved
root input, including declared defaults. Unsupported nested source mappings
remain unsupported. A helper cannot change a directory string to authorize a
different skill source.

The response retains the current run/root identity and runtime owner, the exact
component coordinate and source SHA256, and an inputs digest. Selected responses
use kind `helper-selected-component-controls-v1`; the inputs digest is SHA256 of
that kind, a NUL byte and the canonical JSON encoding of the owned input map.
The engine verifies the original capture and current configuration, then checks
ownership and admission again after inspection. Revoked capabilities and stale
owners cannot retain access through an earlier inspection.

An admitted result includes the effective model, effort, tools, grants, turns,
role/runtime and definition/output digests. Its `selected_skill` object preserves
the engine's `identity`, `binding_ref`, `profile`, `arguments_digest`,
`children_digest`, `resources`, `effective_parent_tools`, `resolved_effort` and
`continuation_requires_evidence`. Argument and child text are not returned.
Admission also requires nonempty engine-owned scoped skill identity. Baseline
results omit `selected_skill` and retain their existing evidence kind.

These reads establish configured controls only. Every response carries
`execution_authority: "none"` and `task_payload: "not_validated"`. They do not
prove native execution, required child completion, continuation, independent
verification or a mounted consumer's complete source closure. Consumers must
keep execution holds until those separate checks pass.

## Scoped native assessment handle finalization

The original issue-alternatives disposal barrier requires all assessment handles
to close and all writers to stop. A terminal workflow result or `agent/status`
projection does not prove that barrier. A dedicated inline root helper can opt
in with these captured declarations:

```yaml
finalize_assessments:
  needs: [analysis]
  container: {files: [helpers/]}
  steps:
    - id: finalize
      argv: [python3, /actions/helpers/finalizer.py]
      protocol: action-v1
      effect: external_mutation
      caller-deadline: original-context-v1
      native-handles: close-direct-needs-v1
      input-schema: {type: object}
      output-schema: {type: object}
```

The generic reusable helper remains undeclared. Both
`get_current_native_handles_v1` and `finalize_current_native_handles_v1` accept
only `operation`; callers cannot select a root, path, dependency or worker.
The original immutable root source selects its direct `needs` and every actual
physical reusable, repeat and ordered descendant journal under those jobs.
Every selected job must be terminal. Unrelated root jobs remain outside the
scope. Shared workers, ambiguous ancestry, provider-created child workers and
supplied-skill child handles are refused rather than omitted.

Bindings and checkpoint validation can only read. Execute and reconciliation
may close only through that original external-mutation declaration, under the
existing caller deadline. Schema v15 retains immutable scope, job and worker
admission fences. Those fences prevent new subtree attempts, reusable/ordered
children, worker turns, sends, reopens and recovery admissions. The engine then
cancels and joins the selected manager producers and rechecks every message,
managed attempt, invocation and unresolved tool effect. A fence alone never
asserts cleanup. Owner changes and process restarts repeat that audit.

The bounded `helper-native-handles-v1` response carries `current_run`,
`capture_identity`, `scope_digest`, `finalized` and ordered `handles`, with
`execution_authority: "none"`. Each handle preserves its original physical
run/workflow/job/step/iteration/attempt, `attempt_status`, worker identity and
presence, `closed`, and actual message observations. Each message retains its
sequence, original generation/status, session fingerprint, result digest,
terminal state and cleanup confirmation. Failed and partial outcomes remain
historical. A pre-spawn failed dispatch can have no worker or messages.
Recovery aliases name `message_owner_attempt_id`; only that original handle
contains the messages. A completed successor can preserve a lost earlier
physical completion without rewriting it or duplicating provider work.

The response ceiling remains 1 MiB. Enumeration refuses more than 4096 physical
members, 8192 nodes/attempts/messages, or 64 MiB of retained comparison bytes.
These deterministic checks establish scoped handle closure with a scripted
session backend. They do not qualify live providers, actual container mounts,
the public issue procedure, or permission to dispose application evidence.

A later disposal helper in that same fixed physical root job and iteration can
declare `native-handles: inspect-prior-finalizer-v1` and
`finalizer-step: finalize`. It must retain `action-v1`, `external_mutation` and
the original caller deadline. The named step must occur strictly earlier in
the captured job and itself declare `close-direct-needs-v1`. This grants only
the operation-only `get_current_prior_finalizer_v1` read, never another close.

The closed `helper-prior-finalizer-v1` response contains `version: 1`,
`execution_authority: "none"`, the disposal helper's `current_run`, the proven
historical `finalizer_action`, and `native_handles`. The nested handle evidence
uses that historical original action and the current runtime owner and phase.
The latest physical finalizer ActionAttempt must be completed and succeeded,
match its captured contract and exact input/binding fingerprints, and survive
a final byte/revision comparison. A fresh original scope audit must prove all
durable fences, closed workers, terminal messages and joined runtime cleanup.
Owner changes and process restarts repeat that audit; a closed worker row alone
does not prove cleanup. No caller root, path, step or handle selector is accepted.

This observation grants no disposal permission or writer lock. An application
must still hold its canonical writer exclusion and join its committed ordinary
receipt to fresh evidence before each unlink. The deterministic reader checks
do not qualify the public disposal procedure or container/provider execution.

## Iter identity capture

The finite typed identity-capture operations retain the original `dk-pr-iter`
scope, with engine-selected purpose `iter-identity` and correlation
`cf-iter-identity-v1`. They accept an intent and expected configured/pure plan
identities, without native roles, result coordinates or caller-selected
correlations. Admission requires one container action, its original-deadline
opt-in, one request input and the direct declared identity output. The original
native-session operations reject this purpose.

`read_identity_capture_result` returns only the finalized declared identity
output after joining its root, job and step projections to the original
completed action journal and captured input. The result carries
`execution_authority: "none"` and the first retained `caller_deadline` separately
from helper output. It grants no routing, review, approval or publication rights.
A completed receipt remains readable after expiry; it cannot renew execution.

The enclosing workflow's optional `capture_identity` is the subsidiary's actual
`plan_identity`, distinct from an asset/source capture digest. Its one-shot
reservation includes this join. Configured inspection and admission load the
original fixed capture under the same full scope, verify its completed receipt,
and intersect the current context with its retained end and boot binding.
Admission freshly checks the capture again before preparation; lookup checks
that the admitted root retained that same original budget. Historical omission
keeps the existing workflow path. The Iter host must require the join, clip its
local admission work to the engine-owned first end, and derive any routed
request through the existing preflight; original and routed request paths need
not be identical. The runtime route still performs its independent identity
recheck.

The authenticated ready capture result also binds the private dispatcher
continuation to that first budget. Every subsequent semantic or admission call
intersects its actual context, including in-flight controller HTTP. The supervised
Python lifetime uses the same end; its existing guardian stops and reaps local
children, including Git descendants. A later authenticated result cannot extend
an earlier budget. No host deadline setter or deadline JSON field exists.

If the ready budget already expired or belongs to another Linux boot, the
supervised dispatcher is canceled before the result can resume Python. Completed
receipts remain independently readable from the typed controller endpoint. A
fixed read-only observation allowlist cannot start work; the host still checks
its authenticated end and boot before local preflight. An unready or rejected
result installs no budget or timer. Runtime cleanup removes timers and outer
cancellation remains effective. The enclosing workflow's explicit
`capture_identity` and independent controller check remain required.

## Dispatcher startup observation

Before recovery, the controller checks retained dispatcher admissions without
executing or resuming work. One startup observation verifies each native family
once under the installed policy, including the existing captured source and
current engine checks. It detaches only the run identity and package, request
and hash projection before verifier callbacks can retain mutable graphs. Every
member still receives its original dispatcher projection, package asset and
workspace checks. Ordinary families retain complete `Load` validation.

The detached projection is limited to 4096 members and 64 MiB per family;
exceeding either limit refuses startup. A final fresh query compares complete
membership and exact record/snapshot hashes, generation, owner and origin for
all rows, rejecting changes during the observation. No verified view survives
this call or grants execution authority. Later recovery and resume keep their
independent admission and owner fences.

## Authenticated retained source closure

Each identity read obtains the original-action, active-owner and root rows from
one complete-family verification. Its final transaction checks the exact family
membership and every retained record, snapshot, generation, owner and origin,
then independently joins the original admission and active execution fence.
Private row observations are bounded to 4096 members and 64 MiB and never leave
the query. Subsequent reads freshly verify the family and reject changed source,
admission or ownership.

The supplied-control consumer must associate its compact helper mount with the
complete original staged source before using a component result. The bounded
`get_current_source_closure_v1` task-state operation supplies that missing
association. Its request accepts exactly `{"operation":"get_current_source_closure_v1"}`;
there is no source path, root, identity, offset or other caller selector.

The engine verifies the active capability's original admission and current
configured engine, then selects the original physical `action-v1` helper's
captured file declarations. It requires the independently retained, root-owned
helper bundle to match those declarations and verifies its owned files. Missing
or unpinned bundles, unsupported nested/foreach helper coordinates and ordinary
commands cannot supply this proof. After projection, admission and the current
owner/generation are verified again by a separate complete-family read. The entry
identity and source projection share the same verified capture; the final read
never adopts that earlier proof. Recovery keeps the original physical helper
coordinate and bundle while reporting the active runtime owner.

The version-1 response has kind `helper-source-closure-v1`,
`execution_authority: "none"`, the existing `current_run`, opaque
`capture_identity`, and these three source fields:

- `source_manifest` is the original complete `AssetBundle` inventory, with exact
  source paths, original permission bits, file sizes/SHA256 and explicit directory
  entries. Directory kinds carry size zero and no SHA256. Its ID is the existing
  SHA256 of the Go JSON struct `{version,entries}`.
- `helper_capture` contains the original physical `workflow`, the retained
  `bundle` and ordered `{source_path,mount_path}` aliases. Aliases use the bundle's
  mount-path order. Bundle ownership is the original root, including for nested
  helpers. File modes are the materialized read-only modes, `0444` or `0555`.
  Its ID retains the existing SHA256 of the Go JSON `HelperFile` array.
- `sources` contains every non-mounted regular source as `{path,data}`, in source
  manifest order. Data is exact base64, including an empty string for empty files.
  Mounted files and directories are absent from this complement.

The entire response must fit the existing 1 MiB task-state ceiling. The engine
accounts for base64 and metadata before copying complement bytes and refuses an
oversized closure in full. There is no partial success or pagination. Every
source was explicitly classified nonsecret at original native admission; this
operation reads only that immutable capture and its owned helper bundle.

A consumer must check the actual compact mount's aliases, normalized modes and
bytes against this inventory before combining those bytes with the complement
and original modes. Package-specific closure validation remains a consumer
requirement; unrelated workspace configuration in the native capture does not
become package source. The proof grants no execution authority and does not
establish provider execution, actual container mounting or workflow readiness.

The separate `TestAuthenticatedRetainedSourceCFConsumer` component joins the real
configured runner, native binding, executor/action journal and authenticated
task-state service to CF's original Python source/control reader. It uses a
fixed helper caller and unchanged staged package. Its skipped native source scope
receives the complete original call inputs for component inspection. A declared
test boundary replaces container execution with the pinned local Python reader;
it refuses arbitrary commands and skips the native source scope before
execution, so no native task is dispatched. The engine
generates the original helper deadline from the fixed caller's 15-second context.
The Python reader retains its existing shorter inspection cap.

This component requires separately supplied immutable CF source/reader fixtures
via `AW_CF_SOURCE_REQUEST` and `AW_CF_SOURCE_WRAPPER`, and a clean engine build
with truthful recorded commit/source metadata. Their SHA256 values are pinned in
the test. A source-owned catalog can supply freshly generated immutable fixtures
with explicit `AW_CF_SOURCE_REQUEST_SHA` and `AW_CF_SOURCE_WRAPPER_SHA`; the test
compares those hashes and emits them with the actual build metadata. Without
those prerequisites the ordinary test suite skips this external
component; that skip is not qualification evidence. Run the explicit test with
`-count=1 -timeout=90s` and those prerequisites to qualify it. An optional
`AW_CF_SOURCE_EVIDENCE` directory receives read-only summaries with actual engine,
root/action/owner and caller-deadline identities. No capability token is retained.
The fixture proves local consumer/transport/configured-control composition only;
actual container mounting, native execution and public whole-procedure acceptance
remain separate required checks.
The unchanged CF workflows use workspace-relative reusable references, so this
fixture retains their original source paths; it does not qualify relocated
physical prefixes that would require source specialization.

## Deterministic acceptance evidence

| Contract | Regression evidence |
| --- | --- |
| Authenticated selected-component controls match the actual configured engine; original source mappings and ordinary siblings stay strict | `TestRetainedSelectedComponentActualConfiguredControls`, `TestRetainedSelectedComponentRejectsSourceRemapAndEngineDrift`, `TestRetainedSelectedComponentKeepsOrdinarySiblingStrict` (recorded clean build metadata required) |
| Closed selected queries retain read-only phase, capability and owner fencing | `TestHelperSelectedComponentAuthenticatedPhasesAndClosedQuery`, existing helper component ownership and schema regression tests |
| Original full source can be reconstructed from the authenticated retained helper mount and bounded complement, including modes, explicit directories, empty files and recovery ownership | `TestHelperSourceClosureAuthenticatesCompleteOriginalInventory` (actual executor/SQLite/action journal and owned helper bundle; deterministic declared container boundary) |
| Source reads reject selectors, revocation, stale/finalizing owners, changed admission/engine/helper files, incomplete helper associations and oversized closures | `TestHelperSourceClosureRejectsSelectorsAndChangedAuthority`, `TestHelperSourceClosureRefusesIncompleteAndOversizedProjection` |
| Unchanged assessment/configuration leaves; typed/numeric defaults/overrides agree with imminent controls | `TestInspectPlanUnchangedConsumerLeavesResolveEffectiveControls`, `TestNativeOccurrenceControlsAgreeWithInspectedDefaults`; original consumer files retained under `pkg/clirunner/testdata/captured-consumer` |
| Configured selection available before catalog; independent same-provider native/broker grants; Claude effort rejection | `TestInspectPlanRuntimeSelectionPrecedesCatalogAdmission`, `TestActualRuntimeSelectionRejectsChangedConfigBeforeGraphAdmission`, `TestInspectPlanEngineBrokerRoleGrantsAreIndependent`, `TestInspectPlanParameterizedClaudeEffortRejected` |
| Unknown native controls/conditional/reusable/item occurrences stay pending until actual admission | `TestInspectPlanEnvelopePendingDoesNotAdmitRuntimeBranches`, `TestNativeEnvelopeAdmitsActualPendingOccurrenceAndRetainsWitness`, `TestNativeEnvelopeDynamicReusableInputsAndConditionRemainCaptured`, `TestNativeEnvelopeOrderedItemsAreIndependentlyAdmitted` |
| Unchanged helper graph: persistent-state declaration, captured files, `action-v1`, external mutation and named secret environment references | `TestNativeEnvelopeUnchangedConsumerHelperSecretReferencesAndAmbientCallbacks`; real executor/SQLite/action journal with an explicitly identified deterministic container boundary |
| Registered Go actions retain exact implementation/schema/effect authority | `TestNativeEnvelopeRegisteredActionManifestAndRecovery` |
| SQLite empty-map normalization, dispatcher seal and retained request key survive package resume | `TestNativeEnvelopeAdmitsActualPendingOccurrenceAndRetainsWitness`, `TestNativeEnvelopePackageRequestIdentitySurvivesResume` |
| Before-effects stale workspace/engine/registry rejection; completed/uncertain identities retained | `TestNativeEnvelopeRejectsBoundarySubstitutionBeforeEffects`, `TestNativeEnvelopeChangedEngineRejectsRetryWithoutEffects`, `TestNativeEnvelopeRegisteredActionManifestAndRecovery`, existing `TestNativeExecutionExpectedIdentityRejectsChangedCapture` |
| Durable answer continuation preserves occurrence and completed producer | `TestNativeEnvelopeDurableInputContinuationPreservesOccurrence` |
| Successful and rejected inspection have no command/provider/network/state effects; prompt/secret material is not echoed | `TestInspectPlanParameterizedEnvelopeHasNoRuntimeEffects`, `TestInspectPlanUnchangedConsumerLeavesResolveEffectiveControls`, existing decoded credential and process/network regression tests |
| Prompt expansion remains bounded and existing static-native storage/recovery stays supported | `TestInspectPlanParameterizedPromptConstructionBudget`, existing `TestNativePlan*` and `TestNativeExecution*` regressions |
| Shared source reads stay constant within a family read; every witness/link/engine comparison and fresh corruption check remains mandatory | `TestNativeEnvelopeSharedSourceReadsDoNotScaleWithFamily` (Linux file-open observation), `TestNativeEnvelopeFreshLoadsVerifyEveryWitnessAndOwnedLink`, `TestNativeEnvelopeFamilyVerificationRemainsCancellable` |
| Ordered recovery uses the pertinent indexed journal and preserves exact admission/plan/input checks | `TestNativeEnvelopeOrderedLookupScopesHistoryAndUsesPrimaryKey`, `TestNativeEnvelopeOrderedLookupRetainsExactAdmissionChecks` |
| Current executor workspace binds Resume/retry before factories or effects, retaining completed/uncertain identities in both static and envelope paths | `TestNativeBoundChangedExecutorWorkspaceRejectsResumeAndRetryBeforeEffects`, `TestNativeExecutionActualEnvelopeRejectsChangedExecutorWorkspaceBeforeFactory` |
| Pending controls cannot bypass resolvable sibling or request-wide construction limits; repeated inspection is stable | `TestInspectPlanPendingControlsCannotHideResolvableSiblingBudgets`, `TestInspectPlanPendingControlsRetainRequestWideBudget` |
| Actual clirunner prepares shared source projection once per pass while independently checking physical members | `TestNativeExecutionActualEnvelopePreparedProjectionDoesNotCopySourcesPerMember` (allocation bound), `TestNativeExecutionActualEnvelopePreparedProjectionPreservesIndependentChecks` |
| Wrong expected identity or incompatible installed store engine/boundary rejects Run/Prepare before setup or persistence | `TestNativeEnvelopeInitialAdmissionRejectsBeforeSetupAndPersistence`, `TestNativeExecutionActualInitialEnvelopeAdmissionRejectsBeforeSetup`; compatible installed envelopes remain readable through the installed policy |
| A runtime-pending model cannot admit an unsupported checklist | `TestNativeEnvelopePendingModelCannotAdmitChecklist` (ordinary-valid syntax, Run/Prepare before-effects rejection), `TestNativeExecutionActualPendingChecklistRejectsInspectAndBind` |
| Pending controls cannot hide independently known invalid turns; valid dynamic siblings remain supported | `TestNativeEnvelopePendingModelCannotHideInvalidTurns` (Run/Prepare before setup/effects/state), `TestNativeExecutionActualPendingControlValidatesKnownSiblings` (repeated actual inspect/bind, fractional/zero/overflow rejection and valid integer pending binding) |
| Omitted or partially supplied container UID/GID retain exact ordinary effective identity through Run/Prepare, Resume and retry | `TestNativeExecutionActualContainerDefaultIdentitySurvivesRecovery` (local metadata executable, no inspection probes, changed effective identity with renewed witness refuses) |
| Actual native dispatch does not copy unrelated captured buffers and rechecks current controls at every dispatch | `TestNativeExecutionActualNativeDispatchAvoidsResourceCopies` (real Runner gate, actual SQLite/workers, three deterministic native turns, 4 MiB resource allocation bound, changed current model/tools/runtime/grants/workspace and between-turn controls, completed retry reuse) |
| Replacement current runner configuration/tools/runtime rejects Resume/retry before captured role restoration, preserving queued/completed/uncertain admissions | `TestNativeExecutionActualReplacementRunnerRejectsBeforeRestoreOrQueue`, `TestNativeExecutionActualStaticReplacementRunnerRejectsBeforeRestore`; unchanged replacement configurations continue/reuse valid work |
| Real multi-step effect path performs one fresh source restoration per later step, without trusting earlier verification | `TestNativeExecutionActualEffectPathRestoresCaptureOncePerStep` (Linux file-open counts), `TestNativeExecutionActualSourceCorruptionBetweenEffectsRejects`, `TestNativeExecutionActualCurrentEngineChangeBetweenEffectsRejects` (ordinary and lifecycle boundaries) |

Installed dispatcher composition and its controller result/gate fixtures are a
separate consumer of this contract; see the dispatcher bridge documentation.


## Bounded workflow status wait

`wait_workflow_status(workflow=..., run_id=...)` accepts the same closed original
workflow/read shape as `workflow_status`, with no cursor, duration or options.
A terminal root returns after fresh complete verification. An active root waits
within the same observation request and its existing caller deadline. Scalar
family row fences and SQLite change markers detect checkpoint advancement without
decoding snapshots or retaining a transaction/cursor between ticks. Pooled
connection replacement does not erase the bounded family fingerprint.

Every changed response freshly verifies the full installed/current engine,
original source and family, then the original admission and dispatcher projection.
An unrelated write may therefore return an authorized unchanged lifecycle.
Cancellation or expiry returns an error, never the initial partial status.
Nothing is cached across requests or grants execution authority.

The private HTTP status-wait carrier derives only an existing context end,
intersected with an already captured original end when present. A caller without
a context end retains the historical immediate `workflow_status` behavior.
On Linux, ordinary typed lookup, status, result and gate reads also carry the
HTTP client's existing timeout, bounded by any earlier caller end. Neither path
introduces a new timeout or JSON deadline option. Completed evidence remains
observable from a fresh bounded observation context after the execution budget
expires; incomplete execution never receives that fresh observation allowance.

## Authenticated original root source

`get_current_original_root_source_v1` accepts only its operation name. It reads
the admitted native capture's original entry, including when the authenticated
helper belongs to a reusable child. A helper path, root, run, identity or other
selector cannot change that entry. It requires the same current source, engine,
complete-family, admission and owner checks as the retained-source reader, and
repeats current ownership verification before returning.

The closed response is `{version,kind,execution_authority,current_run,
capture_identity,root}` with version `1`, kind `helper-original-root-source-v1`
and authority `none`. `root` contains the exact original `workflow`, permission
`mode`, byte `size`, `sha256` and base64 `data`. The file must be nonempty,
explicitly nonsecret and at most 256 KiB; the existing 1 MiB response limit still
applies. This finite projection does not require a structured HelperBundle or
export other source files. Read-only helper phases can observe it; it grants no
execution, closure-completeness or mutation authority.


## Authenticated captured source mount metadata

An installed dispatcher helper's actual physical launch can read
`get_current_source_mount_v1`. The request contains exactly its operation name.
It selects neither a path nor a run, and grants no execution authority. Generic
native workflows without captured dispatcher provenance retain their original
launch behavior and cannot use this operation. An installed capture missing its
native binding, source or admission is refused.

Each actual helper capability is associated once with its created container
session and immutable source pin. A shared task-state endpoint has no global
source binding: independent bindings and checkpoint hooks own independent
sessions, while execute hooks join the actual resident job session. A token may
exist privately before metadata sizing, but neither token nor descriptor reaches
a helper until source association and final checks succeed. Failure revokes and
joins its readers before an independently owned handle closes.

The response contains only `version`, `kind`, `execution_authority`,
`current_run`, `capture_identity`, `source_manifest`, `helper_capture` and
`source_mount`. Version is `1`, kind is `helper-source-mount-v1`, and authority
is `none`. The source mount identifies the fixed `/engine-captured-source`
read-only root, original run, source bundle and `identity-relative-v1` mapping.
It carries no source byte complement or host path. The original complete source
manifest and helper aliases remain unchanged; the full metadata response must
fit the existing 1 MiB ceiling before physical launch.

The read verifies the actual capability, live session and owning execution, then
fresh installed/current engine policy, exact original source, admission and all
required family members. It independently repeats the full proof before its
final owner, row, source and effect fences. A stored association is not a lease.
Cancellation, expiry, revocation, closed session and changed source or owner
return no metadata. Preparation and reads spend the existing helper caller end;
the intended consumer retains its original 15-second helper and 2-second reader
bounds. This operation adds neither a timeout option nor a fresh allowance.
Runtime object ownership checks alone do not prove a mount is read-only: the source-aware guardian retains the kernel mount checks before
work and each resident Exec.

Only this mount metadata projection recognizes an existing structured helper's
unique authored and retained physical step ID and flattened position. Shared
containers support nested sequence blocks, not parallel blocks; unchanged
workflow validation enforces that rule. Ordinary lifecycle handlers and
for-each parent jobs acquire no helper authority. The existing full source-v1
operation keeps its direct-step selection, response bytes, size limit and
refusals. No consumer, selected-skill acceptance or physical source transport
qualification is implied by the source-only scripted API tests.

### Fixed owner mapping in source mount v2

`get_current_source_mount_v2` accepts exactly its operation name and retains the
same eight top-level fields. Its version is `2`, kind is
`helper-source-mount-v2`, and authority is `none`. The source mount version is
`2` and adds exactly `owner_mapping: {version: 1, kind:
"local-podman-keepid-engine-owner-v1", uid: <integer>, gid: <integer>}`. The IDs
are positive and below `2^32-1`; no path, owner selector, source bytes or new
allowance is accepted. The complete response retains the 1 MiB ceiling.

The first supported subset requires an actual local Podman session, empty
retained endpoint, real/effective nonroot engine UID/GID matching its pinned
policy, and its genuine create request's `User` and `KeepID`. The actual held
source tree must have those same owners. The candidate is private to the
created session; exported runtime-owner fields cannot construct it. Docker,
remote/root/foreign policy or source owners and absent candidates refuse v2.
They do not change old v1 behavior or permit fallback in a strict v2 consumer.

Every resident user-override entry is privately remembered. A first
fully authenticated v2 read activates the owner restriction only if no
nonempty override ever entered, including one still in flight or subsequently
failed. Prior empty-user work is allowed. Activation is irreversible; later
nonempty user overrides are refused before execution. Before activation,
legacy override behavior remains unchanged, but its history prevents v2.
Short state transitions and Close share a mutex; no runtime/SQL/filesystem I/O
or whole workload is serialized under that mutex.

Every v2 response still requires independent fresh initial/final full
installed/current policy, source, required-family, admission, actual capability,
created session, current owner, row/effect and caller-end checks. Numeric
mapping alone proves neither source contents nor kernel read-only flags. The
helper must independently match its real/effective UID/GID and held source
owners; the unchanged source-aware guardian verifies the fixed kernel mount.
Scripted API/unit qualification does not establish physical KeepID support or
whole workflow success. A real supported kernel/container positive remains a
separate requirement under the original 2-second reader/15-second helper end.
