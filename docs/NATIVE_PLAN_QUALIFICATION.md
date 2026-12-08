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

## Merged-engine qualification attempt

The frozen full-run inputs are engine
`4a743e8143761ed683509c52527d52a9b6c97221`, source fingerprint
`d41a780d51a51d3b1ff39b0685db5a8c8288e59fabce3abd032278608adcf037`,
and consumer `c90add7112482ef44373f4237b240a6ed285b00b`, tree
`5ca1b01132ebc7cee23428f0748e3552079f9cc9`, from
[cf-workflows PR #370](https://github.com/dk-code-factory/cf-workflows/pull/370).
The consumer command archives those selected Git objects and applies a committed,
SHA-checked compatibility projection to 14 files. This identifies a derived
fixture; it does not qualify unmodified consumer main or the unavailable
historical consumer `152df53aba955aef359ea58440c77c894a70f580`.

| Frozen-input identity | SHA-256 |
| --- | --- |
| Raw consumer inventory | `dafc0400c0d71b101a316aba2c8e905996129cb8c4b075cfd12abdfc105dd65c` |
| Derived consumer inventory | `3c0b57526d25160ec69cca091939d66ad5d2800be5c495bf40e399ec4c3eb0b7` |
| Qualification manifest | `364a08f30c528f74276966f68212e37af554bc1374fefe1aeee0e406fa14b1a1` |
| Compatibility patch | `b4b73ac7f1d25f91e76b2c3d63e61c20e2b748528611427c22374138709fe1dc` |

The ordinary package command and independent source-enabled unittest retain
separate state and original roots. The original acceptance assertions require
11 native sessions, 57 helper executions, completion/readiness, original-root
lookup and reentry, completed-root controller restart, isolation, package/source
preservation, forbidden-effect controls and bounded cleanup. All four roots
passed those assertions with application completion and readiness. All eight
owned-controller cleanup records contain no errors or survivors.

| Attempt | Host | Original root | Acceptance result | Proof JSON SHA-256 | Controller elapsed seconds |
| --- | --- | --- | --- | --- | --- |
| Ordinary package | Codex | `731feee2a44029c0755b0a03e38faf22` | Passed | `fced1c68c2b511d5d37fb5f876550a25641dc1525245d5e99fc4a7d4b9cde6b8` | 3019.689199264 |
| Ordinary package | Claude | `9180ab05747c04f08608ecc9929e993a` | Passed | `6b8872902e4e3aec73ce6f02b7ead6853b866cb761e408826fc0a4c199c92b0f` | 2983.085124887 |
| Independent repeat | Codex | `185b91871393d680169ea3841b15ab7d` | Passed | `82b87239c4be25cb1b95a6dc4d830d6651adbefd05becd2de74b68aac3b5da15` | 3014.421360568 |
| Independent repeat | Claude | `b89fc6559aa15f448b2cbb4c01cf239e` | Passed | `8881dbc7810c2c3cbf6b5c1cedeb6cd493a8717610a56388fcedae7ceec97efa` | 2973.928553393 |

Controller elapsed time is the difference between the persisted original root's
`started_at` and `finished_at`. It is distinct from the harness's monotonic
observation interval, its unchanged 3,600-second assertion and the elapsed time
of the entire two-host command. The unchanged per-root 3,600-second monotonic
assertions passed; the proof JSON does not expose their exact measured intervals.
The ordinary command and its outer runner both returned zero, with a passed
report after 6,292.578394800017 seconds. The repeat unittest returned zero and
reported `OK` after 6,282.202 seconds; its outer runner returned one after
6,282.327475256985 seconds and retained a failed report.

The frozen repeat wrapper has a collector defect: it wraps a separately loaded
builder module rather than the `tests.test_package.build_check.main` function
used by the original unittest. The original source-enabled acceptance unittest
still executes unchanged. Its actual test result and generated artifacts must
be recorded separately from the outer wrapper's missing-summary failure.
The retained launcher log records the missing-summary diagnostic. The failed
report remains failed; it is not relabeled as a successful collector run. Two repeat build outputs were retained while execution
was in progress. A terminal audit verified their 610 retained files and both
build manifests against the observed inventories. Their source and package
digests match the successful ordinary command:

| Build identity | SHA-256 |
| --- | --- |
| Source digest | `080800c38590b40649cb0e6ad81f311c55f3106c532aa347ee80b65855ef2d70` |
| Package digest | `b85711ad49356fd1105c48757e82443a18268ae7f24cf00535ac3f38360b2393` |

The in-progress observation remains labeled as such. The terminal verification
establishes the retained artifacts' identities; it does not create the missing
successful runner summary.

## Collector correction and source reconciliation

Consumer `d9739c65aa83372a5921f1556cfdd9995198dbaa` corrects collector binding
and lifecycle behavior, adds deterministic regression controls and documents the
prelaunch evidence boundary. Relative to the frozen full-run consumer, exactly
five tooling, catalog, test and documentation files change: the qualification
runner, its manifest, its test, the integration catalog and the qualification
document. All other 1,320 files retain their bytes and modes. All 14 projection inputs and outputs, the
compatibility patch and engine identity remain equal. This accounts for the
delta; it does not turn the corrected runner into a newly completed full run.

Its Git tree is `9c1086b3c0675b3e7c4fe9618500b269791ac9a4`.

| Corrected consumer identity | SHA-256 |
| --- | --- |
| Raw consumer inventory | `7282caa588b7fe23eed050576db259fbe1762dd2d7fd67ae6eea39e2bf5584e1` |
| Derived consumer inventory | `2264363a72adfe015d4d75988e7a28aac9de87651e1408daf42bc6190b739897` |
| Qualification manifest | `b4c33055eab3d44a602946501b6db0827566abe5e5bebb3f8f7427b6888395a1` |

The corrections passed 38 focused tests, including ten qualification controls
for collector binding, lifecycle failures and executable/mode corruption. The
final descendant changes only outcome/reproduction documentation relative to
`3f03cc0a1a144b24160478ec1acec5d2cca4a4d0`. The engine, all 14 projection
targets, original unittest and existing runtime/gate assertions remain unchanged
from the frozen attempts; the collector corrections have separate focused
validation.

The committed instructions reproduce both gates from the preserved corrected
collector revision, using fresh evidence directories and source state:

https://github.com/dk-code-factory/cf-workflows/blob/d9739c65aa83372a5921f1556cfdd9995198dbaa/docs/native-plan-qualification.md#run-and-retain-evidence

The runner and compatibility manifest are committed with that source:

https://github.com/dk-code-factory/cf-workflows/blob/d9739c65aa83372a5921f1556cfdd9995198dbaa/scripts/native_plan_qualification.py

https://github.com/dk-code-factory/cf-workflows/blob/d9739c65aa83372a5921f1556cfdd9995198dbaa/tests/fixtures/native_plan_qualification/manifest.json

No fresh complete full-run pass is claimed for the corrected consumer revision.
The unavailable original consumer/harness and unproved historical
input/assertion equivalence remain explicit gaps after this qualification.

## Acceptance reconciliation

| Criterion | Merged-engine evidence | Boundary |
| --- | --- | --- |
| Committed consumer fixture | Exact committed runner, manifest and SHA-checked projection | Derived fixture; global product pins and historical witnesses retain their own identities. |
| Complete two-host package gate | Ordinary command passed; both original roots passed 11/57 and recovery assertions | Result belongs to frozen `c90add7` with the selected engine. |
| Genuine independent repeat | Original source-enabled unittest passed in fresh state; both roots passed; retained builds match ordinary identities | Original outer collector failed; corrected collector has no complete new run. |
| Bound and root identity | All four unchanged 3,600-second assertions, reentry, lookup, restart and isolation checks passed | Controller timestamp durations are separately identified above. |
| Controller cleanup | Four records per gate, eight total; no errors or survivors | Failed collector attempt remains retained alongside its successful test. |
| Original historical equivalence | Recovered source changes are accounted for below | Consumer `152df53` and its full harness remain unavailable; no equality claim. |

Audit changes to the complete closure, not only `workflows/main.yml`. The later
76-row capture and the #455 consumer differ in executable sources: the main
workflow adds an explicit assignment protocol and repository-drafting output;
task input propagation, helper input/revalidation contracts and native resource
dependencies also change. The current closure includes selected-skill recovery
helpers and the bounded runtime JSON validator. Matching task counts alone
does not prove equality of those source inputs or of the unavailable historical
harness. The current deterministic result does not resolve that historical gap
or justify closing #310 or #480 on an exact-history-equivalence claim. Broader
consumer release readiness remains tracked in
[cf-workflows #10](https://github.com/dk-code-factory/cf-workflows/issues/10).
