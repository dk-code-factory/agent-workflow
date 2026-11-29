# Native plan structural evidence

Captured source ownership is separate from execution permission. The library's
`NativePlanCapture` owns detached classified bytes and normalized inputs; its
record/restore primitives recompute source identity and return detached views.
They do not attest an engine or enable a run. Private engine-bound retention
also recomputes admission against actual build metadata and policy. Wiring that
capture into Run/Prepare, owned storage and recovery before effects remains
pending; the CLI continues to provide inspection reports only.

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
selector, defaulting to `codex`. A selected read-only task reports its exact
native-tool intersection and empty broker grant. Development/unrecorded or dirty engine builds have unverified engine identity
and cannot receive role/occurrence/whole-plan bindings. The public API only uses
engine-owned injected build metadata; it accepts no client build overrides.
Business output cannot create this evidence. `execution_authority` is always `none`.

Instruction expansion shares the file loader's resource and aggregate checks.
Repeated references count toward a 32 MiB config-wide expanded-text budget,
including separators, before text allocation. Static payload checks share the
production prompt/message fallback and exact encoded-input bound. Absolute
definition paths and retained dynamic step-definition bindings remain unadmitted.

This library slice supports static native definition/default occurrences,
selected skills, captured reusable workflow calls and exact catalog selections.
Package skill references, conversations, iteration/condition selection,
reusable-callee step-definition reuse, job containers and dynamic model/workspace controls
remain unadmitted. Static entry-workflow step-definition bindings retain their
existing admission checks. Unresolved occurrences cannot yield a successful
whole-plan identity. The CLI exposes inspection only; execution binding and
revalidation remain unfinished. This slice does not complete #191.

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
Secret forwarding is unadmitted even when its value would be empty.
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
unresolved occurrence suppresses the whole-plan binding.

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
Execution must independently bind/revalidate its actual retained capture before
any effects; the later execution integration must never trust submitted reports.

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
is rejected or unadmitted. Default/development, unknown and dirty engine builds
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
