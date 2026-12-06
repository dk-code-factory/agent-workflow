# Deterministic installed-controller CI

`make dispatcher-installed-test` runs the registered metadata-guarded controller
fixtures for installed sessions, results, gates, helper composition and pure
binding. The ordinary Go test suite retains its normal metadata guards. The
`Dispatcher installed controller fixtures` job runs separately on PRs, main,
merge groups and reusable CI calls, and the `Required` aggregate depends on it.

The runner injects synthetic commit/fingerprint/clean metadata with `go test
-ldflags` only. This identity belongs to temporary test binaries. It is not
source-qualified artifact, release, authentication or live-provider evidence.
The fixtures use disposable packages, scripted SDK/bridge transports and
synthetic authentication; they do not enable provider or publication conformance.

The child processes use `GOMAXPROCS=2`, `-p 1` and umask `022`, preserving the
fixture recipe's identity-bound package modes without changing host permissions.
The command has a shared 15-minute wall deadline, a 10-minute Go test timeout,
and kills its process group if the wall deadline expires.

Before execution, Go discovers the selected tests and must list every required
contract case. Discovery also selects the related scoped-role, enclosing-workflow,
original caller-deadline, bounded workflow-status wait and Iter helper-capture fixtures when present. The
capture fixtures exercise the real configured controller, original action journal,
first-budget join, cold lookup after source removal, expiry, foreign evidence,
transport refusals and closed helper-only source contracts. The private clip fixtures verify local
child cleanup, expired-result refusal before Python continuation and cancellation
of in-flight configured controller inspection.
The enclosing-workflow fixture must execute both `typed-inputs` and `empty-inputs`.
JSON execution evidence must show a run and pass for every discovered case and
every executed child. A missing case, skipped child, nonzero exit, malformed or
unfinished stream, or timeout fails the gate. Gate unit tests exercise these
false-green conditions with local streams and disposable subprocesses.
