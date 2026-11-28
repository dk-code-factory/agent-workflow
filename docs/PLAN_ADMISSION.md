# Native plan structural evidence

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

This initial library slice supports static native definition/default occurrences.
Catalogs, supplied skills, reusable calls, conversations and dynamic controls are
explicitly unadmitted. They cannot yield a successful whole-plan identity. There
is no CLI or execution admission gate yet; this slice does not complete #191.

Identities use the fixed policy revision, domain-separated SHA256 over canonical
JSON, sorted role/source ordering, exact nonsecret source content/modes and
resolved occurrence controls. The manifest includes every supplied artifact;
changing even an unused captured artifact conservatively invalidates role and
whole-plan identities. Exact config and definition bytes remain bound. These
identities are comparison evidence, not signatures or permission tokens.
Execution must independently bind/revalidate its actual retained capture before
any effects; the later execution integration must never trust submitted reports.
