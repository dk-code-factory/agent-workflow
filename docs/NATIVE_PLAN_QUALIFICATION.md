# Native-plan installed-workflow qualification

This record separates the implementation, captured checkpoint data and full
installed-workflow results for [issue #310](https://github.com/dk-code-factory/agent-workflow/issues/310).
The remaining committed-consumer qualification is tracked by
[issue #480](https://github.com/dk-code-factory/agent-workflow/issues/480).

## Acceptance contract

Run the full installed default PR-fix graph for both generated host packages,
then repeat the complete package gate independently with engine source enabled.
Each original root retains its 3,600-second observation bound. The current
complete fixture requires 11 separate native sessions and 57 helper executions,
including the independent verifier, empty-findings fixer and selected response
stage. Reentry, original-root lookup, completed-root controller restart,
discovery isolation, package/source preservation and forbidden-effect assertions
remain required. Every owned controller must pass bounded cleanup.

Native-plan equivalence still includes malformed and legacy error ordering,
partial results, duplicate/unknown/depth/number/canonical checks and encoder and
resource refusals. Each independent family, source, engine, admission, ownership,
policy and recovery observation remains fresh. Paired codec/read benchmarks
describe their own fixtures; they do not establish full-root deadline compliance.

These gates use fake transports and disposable targets. They establish
deterministic qualification only. Live-provider, authentication, publication
conformance and release certification retain their separate requirements.

## Source and evidence history

| Evidence | Exact inputs | Established result |
| --- | --- | --- |
| Original timeout in #310 | Engine `af58730d079e9680b8af68f7e96bee30c1ece845`; reported consumer `152df53aba955aef359ea58440c77c894a70f580`; root `1bd500c10685884921f801c7d0a33057` | Root remained running at 3,600.000835 seconds, with seven native and 31 helper calls last observed. The independent repeat did not start; cleanup separately returned exit code 2. |
| Bounded optimization evidence | #311, #312, #319, #326, #327, #328 and #329 | Differential/equivalence controls and paired measurements are recorded on each PR's actual source identities. Their results are not rebound to a later engine tree. |
| Retained 76-row checkpoint capture used by #328 | Consumer `84410f71b530db80cb7782170c54531f6a975303`; engine `873c7babf6708d03a98d25b70c3fe716865ac49a`; root `4b44c8df1707feecb8d8aca47180da0e` | Post-cleanup data contains 76 snapshots, each retaining 17 workflow definitions, five agent definitions and 28 text definitions. It supports data-only decoder/source comparisons. It is a later failed run, not the original #310 root or a successful runtime qualification. |
| Full package gate and independent repeat in #455 | Engine `14f8b6ff259b43baa83fe0d26e855675f8894e38`; consumer base `8192932570b518e377576a2d187f3ea07e622542` plus the overlay identified below | All four roots completed under their unchanged bounds, each with exactly 11 native sessions and 57 helper executions. Original-root/recovery/isolation assertions and all eight controller cleanups passed. |

The checkpoint-data manifest has SHA-256
`d20601ec9d39f7ba95f699dc284cde08c72741ca0e25dbc7c4d63f319dc588de`.
Its recorded capture time is `2026-12-04T06:03:09.850680+00:00`. The decoded
definitions, source-file hashes and archived package bytes can be inspected as
data without loading a captured run under a new engine or replaying its authority.

The original consumer revision and historical full harness have not been
recovered from the retained Git objects, archived sources or GitHub commit API.
Earlier reconstruction notes describe a ten-native/56-helper scenario; that
historical harness is unavailable for source verification. The recovered full
fixture includes the responder and empty-findings fixer and requires 11/57.
Its earliest recovered source already makes those exact assertions:

https://github.com/dk-code-factory/cf-workflows/blob/79037e2bddb5c76322638c5553d1c72ffdbf16c0/tests/test_installed_main_engine.py#L242-L270

Those counts must not be reduced to reproduce an unverified historical total.
The missing historical harness and any unproved input/assertion equivalence
remain explicit provenance gaps.

## Qualification recorded by #455

The source fingerprint was
`a788414ae6720ac47ac7360177d93db79a0d0bb8a14ef00a2fedf153793d32b0`.
The retained `consumer-pin.patch` has SHA-256
`0d32ee48304d209e9b3e5cdbe5f8cf0898e313a25f20154f7e2b20d016d406f2`.
It adapts engine/SDK pins, obsolete fixture read counts and the newly declared
null `repository_drafting` output. The four boolean completion contracts remain
strict, with foreign-proof and top-level leakage refusals.

| Gate | Host package | Original root | Qualification JSON SHA-256 |
| --- | --- | --- | --- |
| Ordinary package | Codex | `57fbc1ccf89bd2cc9e3faf5ecf83afae` | `a9fa5864b077d55d7e394db27e4614fb3556b435c0f08839ca8239683722a0bf` |
| Ordinary package | Claude | `f830ab0131a0bb71e782379c6d959648` | `1f62d9ab1741928db90ce5cbe5950969ffd8a07801411b001029b4da8e87f709` |
| Independent repeat | Codex | `3f3f9b507b17c3a2715b239dc3ff551d` | `0dc089f2e5186b93c9232ac66f56e7a447a27126871716188549029c20ee08a8` |
| Independent repeat | Claude | `ab616737c42ab75650aebc435a28cfd5` | `b6d93a51db414adff2b22367876b2a2d8bce2bb988de99a1531eb6ce8a058206` |

The complete ordinary package gate took 6,761.027 seconds; its independent
repeat took 6,762.053 seconds. These totals cover both hosts and other package
checks, not one root's observation time. The original per-root bound stayed
3,600 seconds. All four qualification records report application completion and
readiness, and the eight cleanup records contain no errors or survivors.

The full-run result belongs to the PR head above. Focused checks on merge commit
`868af8c36197a6b0aab0a47d8c09e30b9010ba57` are separate evidence and do not
turn that merge, later main, or unmodified consumer main into a full-run pass.
The public result and its limitations are recorded in
[PR #455](https://github.com/dk-code-factory/agent-workflow/pull/455).

## Merged-source qualification

The next qualification target is merged engine
`4a743e8143761ed683509c52527d52a9b6c97221` and a committed consumer fixture.
No full-run result for those inputs is recorded here yet. The consumer
compatibility changes, their exact source revision and the independent gate
results must be recorded before this target can be described as qualified.

| Criterion | #455 evidence | Requirement for the merged-source target |
| --- | --- | --- |
| Committed consumer source | Base plus identified overlay | Commit the audited fixture/compatibility changes and record the exact consumer revision. |
| Complete two-host package gate | Both hosts passed | Record fresh package/build hashes, original roots, terminal results and elapsed times. |
| Genuine independent repeat | Both hosts passed | Run the complete source-enabled package test with fresh state and retain its own results. |
| Root identity, restart, lookup and isolation | Passed on the recorded inputs | Retain every original assertion and all 11-native/57-helper counts in both gates. |
| Bounded controller cleanup | All eight passed | Record all owned controller cleanup results, with no errors or survivors. |
| Original historical equivalence | Historical harness unavailable | Account for recovered source/graph differences and preserve every unresolved assertion/input gap. |

Audit changes to the complete closure, not only `workflows/main.yml`. The later
76-row capture and the #455 consumer differ in executable sources: the main
workflow adds an explicit assignment protocol and repository-drafting output;
task input propagation, helper input/revalidation contracts and native resource
dependencies also change. Helper implementation changes need their own
applicability accounting. Matching task counts alone does not prove equality of
those source inputs or of the unavailable historical harness.

Before closing #310 or #480, reconcile each original acceptance requirement
against committed source and retained raw results, including package/build
identities, all four original roots, invocation counts, elapsed times and all
controller cleanups. Preserve failed attempts and their actual identities.
Document any unresolved historical-provenance or semantic-equivalence gap
alongside the result. Broader consumer release readiness remains tracked in
[cf-workflows #10](https://github.com/dk-code-factory/cf-workflows/issues/10).
