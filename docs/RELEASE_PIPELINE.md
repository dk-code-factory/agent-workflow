# Stable release operations

`.github/workflows/release.yml` is the **sole supported publication mechanism**
for public `dk-code-factory/agent-workflow`. Do not invoke the publisher locally
or introduce another workflow that publishes. The current policy version is
`v0.2.20`; production support remains Linux amd64, subject to complete evidence.
Linux arm64 and macOS live certification, API-key/gateway certification and
Codex managed policy are outside this change.

## Release request authorization

A maintainer's instruction to release authorizes completion of the entire process.
The executing agent prepares and validates the candidate, signs and pushes the
tag, runs required release conformance, verifies the evidence, updates and signs
the report with the existing local maintainer key, publishes the evidence,
approves the eligible certification deployment through the authorized maintainer
account, and verifies the published release. Do not require another approval,
manual JSON edits or manual signing commands from the maintainer.

Every automated prerequisite, immutable evidence comparison and signature check
still applies. Keep private signing keys local and preserve environment
protections. Missing credentials or failed validation block completion; report
the actual failure rather than inventing evidence or refreshing login implicitly.

## Ordering and environments

A stable version-tag push follows this order:

1. Validate the signed annotated tag, version, clean source identity, main ancestry
   and successful exact-commit main CI. Candidate validation needs no evidence.
2. Run the reusable credential-free `pre-release.yml`: native race/tests/vet on
   Linux amd64/arm64, filesystem fixtures, Docker/Podman checks, locked SDK fake
   gateway, three browser projects and the `Pre-release Required` aggregate.
   Each architecture runs six PR-fix, four workflow and two CLI runner shards in
   separate jobs. Native jobs run `make ci-native-check`; all shards
   remain required. CI/CD does not execute macOS jobs.
   PR and pre-release race jobs share `.github/actions/race-shard` while
   retaining their platform coverage, cache workloads and timing names.
   Pre-release uses one matrix for all 24 race shards so manual validations
   share one race-job capacity limit across the three suites. Other native,
   runtime and browser matrices keep their separate limits; tag-driven release
   checks retain full matrix capacity.
3. Build Linux and cross-built Darwin amd64/arm64 archives reproducibly and
   build, test and scan CI fixture images for both Linux architectures.
   Archive construction overlaps two platforms within the existing job. Each
   platform owns its staging directory and archive; both complete builds still
   run and their archive bytes must match. `build-release.py --jobs N` controls
   the platform concurrency for local deterministic builds (default one).
4. In one Linux amd64 `pre-release` job, use the built binaries and exact scanned
   CI fixture image for smoke/session E2E, then the full provider/runtime matrix.
5. Upload an unsigned sanitized aggregate, then open `release-certification`.
   The executing agent validates and signs the report and approves the deployment
   under the maintainer's release authorization. Failed, cancelled or skipped
   prerequisites block this gate.
6. After approval, verify the signed report against immutable same-run E2E bytes,
   pin the verified report, publish the tested artifacts, and verify the release.

Docker CI fixture-image jobs restore public BuildKit layers through the shared
`worker-image-build` action. Each build still validates the resulting image and
exports the exact archive used by runtime checks and scanning. The build uses
private empty registry authentication, a disposable builder, and an owned
cache directory; a failed build preserves the previous exported cache.
Local Docker builds can opt in with `--build-cache <empty-or-owned-directory>`.
Podman retains its existing independent build path. The `Worker image cache`
workflow compares cold/warm image identities and exercises both native Linux
architectures without provider calls.

`test.yml` and standalone `pre-release.yml` remain credential-free and do not
invoke live conformance. PR/main CI runs `make ci-native-check`,
with the complete workflow package distributed across eight jobs and PR-fix
across four jobs. One CLI runner job covers that complete package. The reusable
pre-release gate retains six PR-fix, four workflow and two CLI runner shards per
architecture. The workflow's authored-selection scenarios are separate Go
tests so those scenarios can run on different runners. All shards are mandatory
inputs to `Required`. Shards use longest-first scheduling with measured race
test durations in `scripts/race-test-durations.json`. Workflow partitioning
estimates the longest fixture batch plus the longest concurrent decoder batch,
using the same `--jobs` value on every shard of a package. Other packages use
summed test durations. The recorded commands and
source trees describe those measurements. Discovery determines coverage, and
new tests always run with a one-second fallback weight until timings are updated.
The authored-defaults fixture is reserved alone on workflow shard zero with
`--dedicated-test TestPortablePRFixAuthoredDefaults`, consistently on every
shard. Its placement does not depend on its measured runtime on either CPU
architecture. That shard runs natively on Linux ARM64; native checks and all
other PR/main shards remain on Linux AMD64. The release gate still runs every
race shard on both architectures. The longest workflow shard and native checks
start alongside actionlint and UI checks. Other PR-fix and workflow race shards
start after lint passes. Installed dispatcher checks follow UI checks; CLI
runner and read-only dispatcher checks follow native checks. This reserves
early capacity for the long tests and gives short checks a released runner
without adding a scheduling-only job.
Native fake-gateway checks discover the existing selection in both packages
and distribute it across three isolated Go processes. Every selected test runs
once with its complete subtests, fresh execution and the existing ten-minute
Go test timeout. A discovery or batch failure fails native checks.
Within a selected CI shard, `--jobs` distributes those tests into weighted
batches that run in separate Go test processes. The shared race action uses
`nproc` workers, with half that many Go processes for PR-fix because each process
already admits two isolated recovery fixtures. Workflow fixtures execute
guardian/helper children and have short recovery deadlines, so one fixture batch
runs at a time. Their serial checkpoint differential tests run as ordinary unit
tests in a separate concurrent phase after the fixtures finish. Only the
twenty-one explicitly named private-input matrix tests omit race instrumentation; concurrent
decoder and cache tests, full engine scenarios, unknown test names and mixed
batches retain it. Both phases execute even if one
fails, and their results form one complete shard report. PR-fix and CLI runner
tests use concurrent weighted batches throughout. Each process keeps its own
environment and fixtures; failures from any batch fail the shard.
`--jobs 1` retains sequential execution. The large legacy
checkpoint decoder matrix has independent top-level parts so one test cannot
hold an entire batch. Its twenty top-level tests retain all 204 shape and mutation
cases. `TestRunMarkerCarryCheckpoint10dd` retains its 114 marker cases. Each test
is serial; separate processes run independent unit batches concurrently.
Each timing result records its actual `unit` or `race` mode. The existing
`race-timings.json` artifact and inventory filename also contain these unit
measurements; their names do not imply that every test uses the race detector.
PR/main race jobs place disposable fixtures in a private 3 GiB tmpfs that is
unmounted on exit. A Go `--exec` wrapper redirects only test execution to that
filesystem; initial compilation and compiler caches use the runner's disk.
Native filesystem checks and release gates retain their existing storage.
The race action logs wall time, CPU time and peak memory for further tuning.
Compiler-cache paths are retained in the job environment so nested composite
post-actions can save them after successful checks. Workflow shard 2 writes the
AMD64 PR/main compiler cache with both race and unit outputs; shard 0 writes the
separate ARM64 cache.
Release shards retain their existing writer.
Build caches restore only their own workload prefix, so race jobs do not inherit
unrelated native binaries. AMD64 race caches use a fresh namespace to discard
the historical oversized archives; native and already isolated ARM64 caches
retain their existing keys. Module-cache keys are independent and unchanged.
PR and pre-release shards upload top-level timing reports, including pass/skip
status and the exact selected names, aggregated across their batches. Each report is also printed after
`RACE_TIMING_REPORT=` in the job log. Artifact upload is best effort, so a
telemetry service failure cannot invalidate successful tests. Reports identify
their native OS/architecture. Mixed runner measurements retain per-test platform
overrides in the inventory; unlabeled or unsupported platforms are rejected.
Use only complete successful Linux reports from one source commit to refresh the timing
inventory; skipped tests do not provide passing runtime measurements.
Refresh the inventory with `python3 scripts/refresh_test_timings.py --source-tree
<full-measured-commit> --run-url <CI-run-url> <downloaded-report-files...>`.
The command discovers current race tests without executing them, requires every
test exactly once across the supplied shards, and rejects failed or incomplete
reports before changing the inventory. It removes obsolete test names and skipped
weights, and leaves other packages unchanged. Run it against the measured Go
sources; local Go source changes require new reports.
After successful main-push CI, the separate `Test timing proposal` workflow
downloads the complete race reports and prepares a validated inventory artifact.
It runs outside required CI, keeps the checkout unchanged, and has read-only
repository permissions. Download its `test-timing-proposal-<commit>` artifact
to review the proposed inventory before committing an update. Manual dispatch
accepts a successful main-push CI run ID and applies the same validation.

Local `make test-core` uses `go run ./cmd/test-runner --suite core` to schedule
supporting Go packages and four workflow race shards in one bounded worker pool.
Workflow shards retain separate race and serial-codec phases even with one
worker. Each shard uses one process at a time inside this outer pool, preserving
the global `TEST_JOBS` limit across both modes and all packages.
Set `TEST_JOBS=1 WORKFLOW_TEST_SHARDS=1` to limit concurrency on a constrained host.
For small temporary-filesystem quotas, set `TMPDIR` to a short private directory
with sufficient space for concurrent fixtures. Unix socket fixtures also need
their full socket paths to fit the operating system's path limit.
`make test` adds four PR-fix shards to the same pool. `TEST_JOBS` limits concurrent
Go test commands across all packages and shards (default four);
`WORKFLOW_TEST_SHARDS` and `PRFIX_TEST_SHARDS` control the two shard counts.
PR-fix race commands allow two parallel recovery fixtures. Each selected fixture
runs its complete existing assertions in a private race-instrumented test
process, preserving isolated environment and configuration changes. Direct
`go test ./pkg/prfix` callers can use `-parallel=2` for the same process bound.
The scheduler interleaves suites so they can overlap, waits for every scheduled
test process, and reports failure if any process fails. `make test-support` runs
supporting packages through the same Go scheduler, with fresh execution for CI.
Supporting packages start longest first using measured package runtimes in
`scripts/package-test-durations.json`. Go discovery still determines coverage;
new packages run with a one-second weight and obsolete timings select no work.
The source commit and CI job in that inventory identify its measurements.
CI native jobs use `make ci-native-check` to overlap supporting tests, repository
checks and binary builds in a bounded Make pool after dependency lock admission.
`CI_CHECK_JOBS` controls the concurrent Make recipes (default two); `TEST_JOBS`
continues to bound the supporting test processes. Every stage must succeed, and
Make waits for running recipes even when another stage fails.
The pool runs `test-native`, `check-tools` and `build`. The native test suite
executes the example Python helpers once; standalone `make check` combines
`check-tools` with `portable-prfix-test` to retain the same helper coverage.
Python helper tests belong to `go test ./examples/pr-fix`; they run as part of
that example package, rather than as a prerequisite for core packages.
Local `make test` and `make test-core` allow successful Go test-result reuse.
Use `GOFLAGS=-count=1 make test` to force fresh execution of all local Go tests.
For example, run a fresh CI-style shard with
`go run ./cmd/test-runner --shard 0 --shards 6 --report /tmp/race-timings.json`.
Historical timing provenance retains the commands used to collect it, including
the former Python scheduler. Timing reports reject `--cache` so
CI evidence always comes from an executed test run.
Go compiler caches prefer the current workload, then fall back to another
workload with the same OS, architecture, runner image and Go version. Go checks
source and compiler inputs before reusing outputs; CI race shards still execute
with `-count=1`.
Test discovery uses the race build to warm the compiler cache used by executing
shards and includes any tests selected by the race build tag.
Deterministic validation does not certify a provider.
Manual pre-release validation defaults to two concurrent jobs per matrix, so
large exploratory runs leave more runner capacity for PR feedback. Select
`matrix_parallelism=1`, `2`, `4` or `8` when dispatching to change that limit.
A newer manual run on the same ref supersedes its older manual run. These limits
and cancellation apply only to `workflow_dispatch`; tag-driven release checks
retain full matrix concurrency and keep their original non-canceling behavior.
A manual `gh workflow run pre-release.yml --ref <candidate>` does not replace the
release workflow's mandatory invocation on the exact signed candidate.

## Labeled PR pre-release candidates

Apply `ci:pre-release` to an open same-repository PR to run the release pipeline's
full deterministic checks, reproducible archives, both fixture image builds and
scans, followed by smoke/session and provider/runtime E2E. The label persists:
trusted subsequent pushes and reopening the PR start a new candidate run. Remove
and reapply the label to request a fresh run without a push. Ordinary unlabeled
PR CI does not receive provider credentials. Fork PRs are excluded.

Both the event sender and the person rerunning a workflow must currently have
write, maintain or admin repository permission. Triage permission and
`author_association` do not authorize provider calls. Validation pins the exact
`refs/pull/<number>/merge` commit as `GITHUB_SHA`; it checks the live PR's label,
open state, repository identities, head/base commits, mergeability and current
merge ref. A newer run cancels an obsolete run for the same PR. Authorization is
checked again after existing environment protections, immediately before credentials are
materialized, and before each provider phase. Removed labels, closed PRs, changed
commits and permission revocation stop further admission. Cleanup still removes
owned credentials after admission is revoked. If GitHub has not computed the
mergeability/ref yet, validation fails closed; retry the current candidate.

Provider E2E uses the existing `pre-release` environment and all its configured
approvals and protections. Applying the label as a verified repository writer is
the explicit opt-in for candidate code to use provider credentials; review workflow
and authorization changes before applying it. This mechanism does not add an
approval requirement. Enabling PR access is an explicit administrator migration:

```sh
python3 scripts/release-environments.py --apply --allow-pr-pre-release
```

This adds only the branch rule `refs/pull/*/merge` alongside the existing `v*`
tag rule on `pre-release`. Migration requires the existing custom deployment-policy
mode and `v*` rule; reconcile other modes or policies explicitly before enabling it.
Existing reviewers, self-review policy, timers, admin bypass preference, custom
protection rules and credentials are preserved. GitHub documents the PR merge
branch rule in [deployment branch restrictions](https://docs.github.com/en/actions/reference/workflows-and-actions/deployments-and-environments).
The flag does not change `release-certification`, which remains tag-only.
Creating the label, applying this migration and running paid provider scenarios
are separate operator actions; editing or testing this mechanism does not perform
them or authorize local live calls.

PR artifacts contain the merge candidate and a distinct `pull_request` origin.
They provide testing evidence only. PR runs cannot request certification, attest
or publish a release, and PR evidence is rejected by the release certifier even
if its ref is changed to resemble a version tag. A signed version-tag run must
produce its own immutable automated evidence.

An administrator sets up the existing repository once with:

```sh
python3 scripts/release-environments.py --apply
```

By default, this idempotently configures tag-only `v*` policies on `pre-release`
and `release-certification`. A previously enabled PR policy on `pre-release` is
preserved; the PR opt-in described above is required to add it. The latter requires `dkropachev` and permits self-review.
Existing wait timers, reviewers, bypass preferences, custom protection rules and
unrelated secrets are preserved. Conflicting deployment branch policies stop
setup for explicit reconciliation. Existing credentials are preserved; explicit
rotation uses `--apply --replace-credentials`.

The default files are:

- `CODEX_AUTH_JSON`: `/home/dkropachev/.codex/accounts/dmitry.kropachev.dev+codex+1/auth.json`.
- `CLAUDE_CODE_OAUTH_TOKEN`: `/home/dkropachev/.config/agent-workflow/claude-oauth-token`.

Override paths with `--codex-auth-file` and `--claude-token-file`. Credential bytes
travel through stdin to `gh secret set`, never argv, logs or committed files.
Use [Codex file-backed authentication](https://learn.chatgpt.com/docs/auth) and
[Claude's subscription-token setup](https://github.com/anthropics/claude-code-action/blob/main/docs/setup.md).
The operator obtains a fresh Claude subscription token with `claude setup-token`
when rotation is necessary. The workflow never runs login or updates secrets.
Missing, expired, invalid or rejected credentials fail validation. Any provider's
normal in-job auth-cache changes stay private; secret rotation is always explicit.

Credentials are materialized with private permissions under
`$RUNNER_TEMP/release-provider-e2e`. The same private state survives both phases.
Credential components are masked. Provider adapters forward only the selected
provider's credential route; GitHub tokens stay outside provider subprocesses.
Only selected identity/assertion fields enter the uploaded aggregate. Raw provider
output, SQLite state, config, paths and transcripts remain private and are removed
with owned runtime storage by the always-run cleanup step. A cancelled runner is
ephemeral; never recover its private state into public artifacts.

Repository protections and release immutability are separately configured through
`scripts/repository-settings.py --apply`. Main requires the strict `Required` check,
PRs and resolved conversations. Version-tag rules restrict creation and prohibit
updates/deletion. Release jobs use the ephemeral workflow token, with write
permissions only in `publish`. No signing private key is uploaded.

## Required live evidence

`release/policy.json` owns the full matrix. Phase one requires seven records:
Claude/Codex CLI authenticated smoke, Claude SDK and Codex app-server resume and
interruption, and Claude structured output. Phase two requires nine records:
Claude discovery isolation, nested workers at capacity one, uncertain external MCP
responses, mixed development through CLI and MCP, and container execution and
owner loss on Docker and rootless Podman. Mixed scenarios require actual recorded
invocations and versions from both providers. `agent/run` accepts canonical YAML definitions and uses the workspace-selected
runtime; conformance-only registered Go actions also execute managed Claude turns.

The job installs locked provider dependencies, including the pinned Claude CLI
in `conformance/providers`, the existing Codex CLI and the packaged SDK lock.
It never rebuilds a fixture image for certification. Runtime tests load the
scanned compressed CI archive and verify its configuration digest. These images
are internal validation inputs; users supply their own job images.
Docker runs a separate daemon with private data/exec directories and socket;
Podman uses a separate rootless service, storage and run directory. Only these
owned services are stopped/restarted. No shared filesystem is exhausted.
Each named scenario gets one attempt and a five-minute deadline; the whole job
has a 120-minute limit. There are no automatic scenario retries.

Two runtime-recovery records additionally prove `owner_loss`,
`runtime_unavailable`, `runtime_restart`, `cleanup_recovery` and
`stale_execution_ownership`. Owner loss waits for observed model usage, kills
only the owned fixture controller, verifies that an unavailable runtime retains
cleanup obligations, restarts the same owned service, reconciles cleanup and
rejects a stale invocation owner.

GitHub publication conformance is **separate**. A current instruction to release
authorizes one `disposable-github-publication` attempt for that candidate, with a
five-minute deadline and at most one PR in an existing repository allowlisted by
`release/policy.json`. Validate the fixture, its publication checks and reviewers
before starting, and pass `--allow-publication`. Use the official release package,
or verify whole-package byte equality with the tagged CI artifact before
certification. Ordinary CI authorization never permits publication conformance.
Preserve disposable branches/PRs. Historical budgets authorize no calls and
historical reports cannot certify another candidate. No tool automatically creates
repositories, refreshes login, merges or deletes remote fixtures.

## Tag, inspect, sign and approve

Main push CI completes its active run and retains the newest pending commit through
[workflow concurrency](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency).
PR and merge-queue updates cancel obsolete runs. A successful main commit can
remain the frozen release candidate while newer commits await validation.

Freeze a clean candidate, merge it to main, and wait for exact-commit main CI.
Create and verify the maintainer-signed annotated version tag, then intentionally
push it. Do not move an existing tag. Read-only candidate inspection is:

```sh
python3 scripts/validate-release.py v0.2.20 --phase candidate
```

`--offline` validates only local gates and never authorizes publication. Complete
validation remains the default and retains all signature/evidence requirements.
The candidate phase cannot pin evidence or authorize publication.

After both E2E phases succeed, download the release run's `provider-e2e-<run-id>-<E2E-attempt>`
artifact with `gh run download <run-id> --repo dk-code-factory/agent-workflow
--name provider-e2e-<run-id>-<E2E-attempt> --dir <private-review-directory>`. Inspect
`automated-evidence.json`: candidate, source fingerprint, originating run/attempt,
all assertions, observed provider identities/versions and both exact image IDs.
Do not edit automated records, their order, runtime recovery, origin or images.

The executing agent copies the aggregate to `report.json` and appends the
release-authorized, sanitized `disposable-github-publication` record to
`records`. That publication record must identify this exact candidate and an
allowlisted repository. Remove private `artifacts` paths and preserve actual
assertions, timestamps, versions and authentication mode. Validate all fields,
coverage, same-run automated evidence and exact package bytes before changing
`reviewed` to `true`. This field records completed evidence review; it does not
require a separate human action. The agent signs with the existing local
maintainer key under the release request's authorization:

```sh
gpg --local-user DC4DED587433F319EEE1EB745BD1EAD257F21B89 --armor --detach-sign report.json
```

In a separate worktree on `release-evidence`, preserve the existing branch history
and store the report and detached signature as `<candidate-commit>/report.json`
and `report.json.asc`. Validate the complete signed report, push that branch and
verify the remote bytes. Then approve the exact pending `release-certification`
deployment through the authorized maintainer account. The release request covers
these steps without another confirmation. Approval alone cannot satisfy the
signed-report check; never remove reviewer protections or upload private keys.

After approval, certification fetches the evidence branch, verifies signatures
against checked-in keys and the signer allowlist, and validates every policy row.
It compares automated records exactly with the immutable E2E artifact, including
candidate/fingerprint, run/attempt and image IDs. Another candidate/run, a future
attempt, missing coverage or edited automated records fails. Verified report
bytes and signature are pinned in a separate certification artifact for publication.
Later evidence-branch edits cannot change those pinned bytes. The publisher
revalidates the pinned signature, automated match, source, tag and main CI before
draft-release publication.

## Publication and verification

Archives have normalized timestamps, gzip metadata, ordering, ownership and modes.
The platform-independent `agent-workflow-plugin-<version>.zip` is reproduced
alongside the four engine archives, included in archive provenance and the
release manifest, and checked again after draft download and immutable
publication. Every engine archive includes the matching plugin and marketplace;
the built-in five-skill inventory, LICENSE/NOTICE identity, both host manifests
and marketplace catalogs are deterministic requirements. Built-in plugin/engine
version drift or Codex compatibility drift from `images/pins.json`
blocks packaging. Native plugin model acceptance remains a separate manual
procedure in [conformance/plugin](../conformance/plugin/README.md); it is not a
new recurring release prerequisite or a substitute for existing certification.
The source fingerprint covers all tracked bytes and modes. Builds require the
exact pinned Go toolchain. Scans use current vulnerability databases; high or
critical image vulnerabilities block release.
Workflow setup reads the Go `toolchain` directive from `go.mod` and the exact
Node version from `engines.node` in `images/pins.json`. Keep the Go toolchain
pin and image source tags aligned with those native tool versions when updating
them; setup action revisions and cache policies remain pinned in the workflows.
Release scanners use official Linux binaries whose archive SHA256 values and
versions are pinned in `scripts/release-scanners.json`. Update both architecture
entries from the upstream release checksums when changing a scanner version.
CI caches only those download archives and rechecks their hashes and installed
versions before scanning; vulnerability databases are not cached. CI fixture image
archives use gzip level 1 with the same fixed timestamp and empty filename,
trading a larger compressed archive for less compression time. The compressed
archive checksum is recorded in the image inventory.
Fixture images are built only for CI and loaded from the tested archives without
rebuilding for E2E. Their exact configuration IDs remain in the automated and
signed evidence. They are not uploaded to a registry or distributed as release
assets. npm is used only while building locked provider dependencies; npm, npx
and Yarn are excluded from the fixture runtime. Customer job images remain
user-supplied and must satisfy the documented container contract.

The publisher uploads CLI/plugin archives, dependency inventories, SBOMs, audit
reports, unsigned automated and signed certification evidence, checksums and OIDC
provenance. It downloads each draft asset, compares bytes and verifies provenance
constrained to repository, workflow, commit and tag. It publishes the completed
draft immutably and runs public release/asset verification.

Finalization retains the complete verified asset set as an immutable
`publication-assets-RUN_ID-ATTEMPT` artifact before the publisher starts. A failed
publisher retry downloads that successful job's original artifact, including
both provenance bundles, manifest and checksums. It does not generate new
attestations or finalization bytes. Recovery also prefers this complete artifact;
older signed candidates retain the original reconstruction path. Missing,
ambiguous, expired or mismatched retained bytes stop recovery.

Consumers should verify the signed tag, SHA256SUMS, manifest/provenance and immutable
release membership before extraction. For example:

```sh
git verify-tag v0.2.20
gh attestation verify agent-workflow-0.2.20-linux-amd64.tar.gz \
  --repo dk-code-factory/agent-workflow \
  --signer-workflow dk-code-factory/agent-workflow/.github/workflows/release.yml \
  --source-digest "$COMMIT" --signer-digest "$COMMIT" --source-ref refs/tags/v0.2.20 \
  --bundle archive-provenance.jsonl
gh release verify v0.2.20 --repo dk-code-factory/agent-workflow
```

Obtain `$COMMIT` from the verified tag. Verify `release-manifest.json`
with the same constraints and its manifest provenance bundle. Install by verified
archive; use `agent-workflow doctor` and the bridge setup flow
in `DISTRIBUTION.md`. Both static Linux guardians and their SHA256 inventory are
included in every archive, including macOS archives.

## Retry and recovery

Draft releases are discovered through the paginated release inventory and read by
release ID. GitHub's tag endpoint returns published releases and cannot establish
that a draft is absent. An unreadable inventory, duplicate tag or changed release
identity blocks publication; the publisher never creates a replacement on those
errors.

If a frozen signed candidate has a publisher defect, a repaired main revision can
recover it through **the same `release.yml`**, without changing the tag or building
new artifacts. Dispatch only after exact-commit main CI for the repair succeeds:

```sh
gh workflow run release.yml --repo dk-code-factory/agent-workflow --ref main \
  -f recovery_tag=v0.2.14 -f source_run_id=46939466385
```

Recovery requires a completed original signed-tag run with every prerequisite,
both E2E phases and certification successful, and only publication failed. It
downloads digest-verified original archive, automated-evidence and certification
artifacts. It restores the original same-run provenance bundles and reproduces
the original manifest, whose original attestation must verify before the gate
opens. It creates no attestations and invokes no providers. Missing/expired or
ambiguous artifacts or provenance fail closed. Existing draft asset bytes must
match; published releases cannot be repaired.

Recovery accepts the two recovery-only jobs skipped by the original tag run;
all execution, validation and certification prerequisites must still succeed.
It selects the latest retained certification artifact from that run and uses the
signed report's origin to select its exact successful E2E attempt, including
evidence preserved across a certification retry.

The protected `release-certification` environment must allow the exact `main`
branch in addition to its existing `v*` tag policy for this recovery mode. Keep
its required reviewers and other protections intact. Recovery preparation checks
the repair revision's exact main CI; only its successful immutable recovered
artifact can reach the approval job. Publication revalidates the original signed
candidate, certification, source, main CI and provenance immediately before
effects. It then uses the ordinary download, checksum and immutable-release
verification path.

For a failed certification job, preserve the successful same-run E2E artifact.
Repair/review/sign the report and push `release-evidence`, then **rerun failed jobs**
in that release run. The gate requires approval again. It accepts the original
successful E2E attempt from the same run and creates a new certification artifact
named with the current attempt. It never requires another provider run just to
repair certification. Rerunning all jobs incurs fresh provider calls and creates
another immutable artifact named with the new E2E attempt; old artifacts remain.
Expired/missing artifacts require full validation again; another run's report
cannot be substituted.

A provider failure blocks the certification gate. Investigate private diagnostics and
credential rejection, explicitly replace secrets if necessary, and rerun the
failed job. Do not silently retry a scenario within a job or sign synthetic
coverage. A changed candidate needs a new signed version candidate and evidence.

Publication is serialized by version. Existing draft assets can only be reused
with identical expected bytes/identities. No `--clobber` is used.
A published release stops retries; failed public verification is an incident,
never permission to replace bytes. Immediately after publication, the publisher
allows up to two minutes for GitHub's release attestation to appear, using only
read-only verification. Invalid signatures, duplicate attestations and other
verification failures stop immediately. If that wait expires, investigate and
retry verification alone; never rerun publication for a published release.
Retain original build/provenance artifacts
when repairing a matching draft, since regenerated attestations may conflict.
Never move a signed version tag or delete remote fixtures automatically.

Back up signed tags, the evidence branch, release artifacts, checksums, provenance
and CI fixture evidence independently. Keep private state backups separate. Use the
CLI stopped-owner backup/restore and recovery-bundle procedures; preserve the
pre-restore copy and inspect quarantined work before resuming. Rotate signing keys
through a reviewed main change, verifying the new fingerprint out of band and
retaining historical public keys. Corrections to a published version require a
new patch version and the entire release pipeline.

## Acceptance status

Implemented gates and deterministic fixtures are not live certification. Acceptance
requires both E2E phases to pass in the signed-tag release pipeline before the
certification gate becomes available, followed by verified publication evidence
and a signed report. The executing agent completes certification under the
maintainer's release request. No current candidate is certified merely by
implementing this runbook.
