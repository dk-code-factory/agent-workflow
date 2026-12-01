# Scoped dispatcher bridge deterministic evidence

This matrix describes deterministic implementation coverage for issue #227. It
is not release certification, publisher authentication or live-provider evidence.
The implementation composes the captured-plan admission contract from #226.

| Acceptance criterion | Deterministic evidence |
| --- | --- |
| Installed validation/configuration/clarification and narrow outputs | `TestDispatcherInstalledBoundSessionsResultsAndGates` builds a dual-target package, executes captured Python through the installed typed bridge and actual controller/clirunner, and uses a local SDK-protocol fixture. Validation/configuration return only their selected structured result; independent policy and chosen model come from retained engine records. |
| Declared helper/action/container composition through the installed bridge | `TestDispatcherInstalledHelperEnvelopeUsesActualController` includes the unchanged captured consumer `helper.yml` as a reusable child, with persistent state, exact files, `action-v1` external mutation and secret environment references. Actual controller/clirunner/SQLite action contracts remain in use; an explicitly configured identity-bound fixture handles container effects without a live runtime. Native result/policy/model evidence survives helper recovery and controller restart with exactly one helper execute phase. |
| Stable original run after lost acknowledgement, host reopen and controller restart | The installed fixture drops a successful admission acknowledgement, reopens the dispatcher, restarts the controller, and checks all original run IDs, three separate correlation keys, provider effect count and retained remaining-turn budgets. |
| Changed bound content rejected before effects | Scoped protocol and installed-controller rejection fixtures exercise changed inputs, expected capture, workflow selection, package/source/host, workspace and enclosing-request identity. The existing native-plan verifier independently checks retained captures. |
| Missing lookup versus start authority; persistent uncertain send | `TestDispatcherSessionUncertainSendPersistsAcrossReopen` observes missing lookup before/after a lost transport result and proves a durable receipt prevents another send, including changed/corrupt receipt handling. The installed bridge uses the same engine receipt before HTTP send and controller admission. |
| Original gates and retained answers without another clarification run | The installed fixture reads the pending question, answers through the existing controller endpoint, reads the consumed answer after restart and verifies no additional native effect or clarification run. Scoped gate/result tests reject unrelated original/physical run bindings. Reads also distinguish accepted, canceled and retained replaced lifecycle records; the replaced fixture changes only lifecycle fields because this bridge adds no replacement writer. |
| Existing #193 guarantees and ordinary plugins | The existing dispatcher protocol/runtime/route/controller tests remain in the focused suite. They cover immutable closure/assets, restricted projections, generated dual-host routes, hostile environment and relocation, uncertain ordinary start reconciliation and ordinary plugin behavior. |

The installed fixture requires a recorded **test binary** identity so the actual
captured-plan engine can enforce its normal build gate. It uses synthetic test
metadata and an explicit local SDK-protocol fixture, with no network, provider
credentials, login or GitHub operations. This is an isolated deterministic test
identity; it supplies no released-engine or provider qualification.

```sh
umask 022
GOMAXPROCS=2 go test -p 1 ./pkg/plugins ./pkg/controller ./cmd/agent-workflow -run TestDispatcher -count=1
GOMAXPROCS=2 go test -p 1 ./pkg/controller -run 'TestDispatcherInstalled(Bound|Helper)' -count=1 \
  -ldflags '-X github.com/dk-code-factory/agent-workflow/internal/buildinfo.Commit=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa -X github.com/dk-code-factory/agent-workflow/internal/buildinfo.SourceFingerprint=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb -X github.com/dk-code-factory/agent-workflow/internal/buildinfo.Dirty=false'
make check
make ui-pr-check BASE=0f82f986e18d0b54519ffa5c0a3a17799762b6d3
```

The standard `022` umask preserves the pre-existing `os.CopyFS` fixtures' exact
identity-bound package modes. Permission normalization is confined to each test
process; no shared workspace/state permissions are changed.
