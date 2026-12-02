# Distribution and intentional release

The stable signed-tag release pipeline and its current blockers are documented in
[RELEASE_PIPELINE.md](RELEASE_PIPELINE.md). That runbook supersedes older manual-only
publication instructions below; historical evidence is not current certification.

Initial production certification targets Linux amd64 only. Linux arm64 and macOS
artifacts and deterministic checks remain available; live certification for those
platforms is deferred by `release/policy.json`.

`make dist` builds Linux/macOS amd64/arm64 archives locally, then smoke-tests the
native extracted archive from a disposable directory with fake providers only.
Archives contain the binary, guardian, examples, documentation, licenses,
conformance manifests/executable, bridge sources and exact dependency lockfile.
`agent-workflow version`, health, MCP and conformance share one engine version.
Release builds also record commit, dirty state and an exact source fingerprint.

The `agent-workflow` Codex/Claude plugin ships under `plugins/agent-workflow` in all
four distributions and as `agent-workflow-plugin-<version>.zip`. The ZIP has
normalized ordering, timestamps and executable modes; repeat builds must match.
It participates in checksums, archive provenance, the release manifest and
immutable download verification. The existing `network-runtime` plugin remains
separate in the same marketplace. See [plugin installation](../plugins/agent-workflow/references/installation.md)
for exact-tag installs, upgrades, private offline caches and explicitly selected
uncertified candidates. Python 3.11+ and GitHub CLI are plugin prerequisites;
the engine version must exactly match the built-in installed plugin. Third-party
workflow plugins pin an exact engine version independently of their own version.
Both native manifests and marketplace catalogs are included, with the same five
built-in skills and unchanged repository licensing. The default launcher profile
checks pinned Codex compatibility; every Claude-host launcher invocation uses
`--host claude` instead. See the [developer walkthrough](../examples/workflow-plugin/README.md)
for generated packages, explicit bridge setup and workspace-owned credentials.

Plugin model acceptance is manual and separate from all recurring release
gates. See [the three acceptance subjects](../conformance/plugin/README.md).
After gated publication, verify installation from the actual tagged marketplace,
real manifest provenance, correct platform/build identity and cached offline
execution. Local candidate tests cannot satisfy this post-release check.

After updating Go dependencies, run `make go-deps` and commit `go.mod` and
`go.sum`. This runs `go mod tidy` followed by `go mod download all` to retain
checksums for the full release dependency inventory. Tidy alone can remove
transitive checksums that ordinary builds and tests do not need. Run
`make go-locks-check` to check the complete locks without changing the checkout;
it prints the missing entries and repair command on failure. `make check`,
native CI and release packaging all use this same check.

Node 22+ and selected native provider CLIs remain explicit prerequisites.
`agent-workflow bridge setup` installs only locked npm dependencies with lifecycle
scripts disabled. It never installs/updates provider CLIs or refreshes login.
Generated packages share the maintained Python bootstrap described in the
[authoring contract](PLUGIN_AUTHORING.md#shared-verified-bootstrap). Its explicit
`ensure --claude-bridge` setup uses a separately receipted writable cache; the
verified engine tree stays unchanged. The built-in four instruction-only skills
retain their existing version and Codex compatibility requirements.

```sh
python3 scripts/build-release.py --smoke
python3 scripts/audit-release.py
python3 scripts/verify-release.py dist
python3 scripts/build-worker-image.py --runtime podman --arch amd64
python3 scripts/build-worker-image.py --runtime podman --arch arm64
```

Container images are supplied and maintained by the user. Configure an existing
local image explicitly; execution never pulls an image or selects a bundled
image. The release supplies static guardians and bridge sources for constructing
compatible images. See [container execution](CONTAINER_WORKFLOWS.md) for the
runtime contract. Include the tools needed by your jobs in your own image.

The repository builds an Alpine **CI fixture**, not a distributed worker image.
It supplies Go, Node, Git, Bash, the guardian and locked provider clients for
Docker/Podman and SDK tests. npm is SHA-512 verified and used only in the dependency
build stage; npm, npx and Yarn are absent from the fixture runtime. Base digest
pins, exact lockfiles and the version-constrained Alpine package inventory remain
committed. Fixture builds use empty registry authentication and include no
credentials. Saved image IDs and archive checksums bind the tests to those exact
bytes; they are retained as CI artifacts and are never pushed to a registry or
included in release downloads.

`python3 scripts/verify-worker-image.py --runtime podman --image sha256:...`
checks the exact CI fixture's tools and runs SDK integration tests against a fake
API with external networking disabled. Pre-release and release validation build
and check the fixture on each native Linux architecture. Refreshing fixture base
pins remains an explicit maintenance operation.

`dependencies.json` and `sbom.cdx.json` inventory actual locked dependencies.
`scripts/audit-release.py` records Go call-graph and npm lockfile vulnerability
reports. Security reports are time-dependent evidence; deterministic test CI does
not silently fetch new dependency versions. Rebuild archives after changing
dependencies/toolchain/source, and regenerate checksums after all release report
artifacts are present. Verify all artifacts before publication.

These scripts never upload releases or push registries. Publication requires an
intentional human release action after reviewing deterministic checks,
vulnerability reports, OS/runtime/provider evidence and all remaining gates in
`RELEASE.md`. Schema generation, fake gateways and cross-compilation do not
certify actual provider/platform support. Manual conformance is separate, refuses
CI, and requires explicit named-scenario authorization.
