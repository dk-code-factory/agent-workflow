"""Run deterministic installed-controller fixtures; synthetic identity is test-only."""
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
PACKAGE = 'github.com/dk-code-factory/agent-workflow/pkg/controller'
REQUIRED = (
    'TestDispatcherInstalledComponentControlsEvidence',
    'TestDispatcherInstalledCrossEntryPureEvidence',
    'TestDispatcherInstalledScopedReuseEvidence',
    'TestDispatcherInstalledBoundSessionsResultsAndGates',
    'TestDispatcherInstalledHelperEnvelopeUsesActualController',
    'TestDispatcherInstalledPureConsumerLeavesHaveNoControllerEffects',
    'TestDispatcherPureInspectionLeavesRetainedQueueCold',
    'TestDispatcherPureBindingRejectsDriftAtBothAdmissionStages',
    'TestDispatcherPureSameProviderRolesBindIndependentControlsAndGrants',
    'TestWorkflowWaitStockNilBoundaryTerminalNotStarvedByLocalInvocationTelemetry',
    'TestWorkflowWaitCustomBoundaryTerminalNotStarvedByLocalInvocationTelemetry',
    'TestWorkflowWaitRunnerWrapperTerminalNotStarvedByLocalInvocationTelemetry',
    'TestDispatcherWorkflowWaitHTTPWriteDeadlinePreservesOriginalCaller',
)
# Discovery makes these mandatory as soon as their implementation is present.
RELATED = (
    'TestDispatcherInstalledScopedNativeRoles',
    'TestDispatcherInstalledEnclosingWorkflowBindingAndRecovery',
    'TestDispatcherInstalledOriginalCallerDeadline',
    'TestDispatcherInstalledIdentityClipStopsLocalDescendants',
    'TestDispatcherInstalledExpiredIdentityClipCannotContinuePython',
    'TestDispatcherInstalledIdentityClipCancelsSemanticHTTP',
    'TestDispatcherInstalledWorkflowStatusWait',
    'TestControllerIdentityCaptureHTTPBudgetJoinLifecycle',
    'TestControllerIdentityCaptureRejectsForeignAndChangedEvidence',
    'TestControllerIdentityCaptureExpiredReceiptDoesNotRenewSemanticAdmission',
    'TestControllerIdentityCaptureRequiresOwnedDeadlineBeforeFirstAdmission',
    'TestControllerIdentityCaptureRejectsOtherWorkflowContracts',
    'TestControllerIdentityCaptureJoinRechecksAfterOwnedClip',
)
REQUIRED_CHILDREN = {
    'TestControllerIdentityCaptureRejectsForeignAndChangedEvidence': ('scope','identity','inputs','native-purpose','stale-owner','source','missing-deadline','result','cancel'),
    'TestControllerIdentityCaptureRequiresOwnedDeadlineBeforeFirstAdmission': ('missing','boot','scope','expired','duplicate','malformed'),
    'TestControllerIdentityCaptureRejectsOtherWorkflowContracts': ('extra-job','extra-input','legacy-deadline','root-output','helper-output','extra-helper'),
    'TestControllerIdentityCaptureJoinRechecksAfterOwnedClip': ('scope','owner'),
    'TestDispatcherInstalledComponentControlsEvidence': ('codex/ordinary', 'codex/skill', 'claude/ordinary', 'claude/skill'),
    'TestDispatcherInstalledCrossEntryPureEvidence': ('codex/dk-config', 'codex/dk-preferences', 'claude/dk-config', 'claude/dk-preferences'),
    'TestDispatcherInstalledScopedReuseEvidence': ('codex/subsidiary', 'codex/enclosing', 'claude/subsidiary', 'claude/enclosing'),
    'TestDispatcherInstalledEnclosingWorkflowBindingAndRecovery': ('typed-inputs', 'empty-inputs'),
}
PATTERN = '^(' + '|'.join(REQUIRED + RELATED) + ')$'
IDENTITY = 'github.com/dk-code-factory/agent-workflow/internal/buildinfo.'
LDFLAGS = (f'-X {IDENTITY}Commit=' + 'a' * 40
           + f' -X {IDENTITY}SourceFingerprint=' + 'b' * 64
           + f' -X {IDENTITY}Dirty=false')


class FixtureError(RuntimeError):
    pass


def discover_tests(output):
    """Require real Go discovery, including every required contract case."""
    names = []
    summary = False
    for line in output.splitlines():
        if re.fullmatch(PATTERN, line) and not summary:
            names.append(line)
        elif (not summary and line.split()[:2] == ['ok', PACKAGE]
              and len(line.split()) == 3):
            summary = True
        else:
            raise FixtureError(f'malformed test discovery: {line!r}')
    missing = set(REQUIRED) - set(names)
    if missing or not summary or len(names) != len(set(names)):
        raise FixtureError(f'incomplete test discovery; missing={sorted(missing)}, tests={names}')
    return names


def verify_events(output, expected):
    """A passing wrapper cannot hide missing tests, skips, or unfinished children."""
    required = set(expected)
    for parent, children in REQUIRED_CHILDREN.items():
        if parent in expected:
            required.update(f'{parent}/{child}' for child in children)
    states = {}
    started = False
    passed = False
    for number, line in enumerate(output.splitlines(), 1):
        try:
            event = json.loads(line)
        except (ValueError, TypeError) as error:
            raise FixtureError(f'malformed event on line {number}') from error
        if not isinstance(event, dict) or event.get('Package') != PACKAGE:
            raise FixtureError(f'invalid event on line {number}: {event!r}')
        action = event.get('Action')
        name = event.get('Test')
        if passed or action not in ('start', 'run', 'output', 'pause', 'cont', 'pass'):
            raise FixtureError(f'unsuccessful or invalid event on line {number}: {event!r}')
        if action == 'output' and not isinstance(event.get('Output'), str):
            raise FixtureError(f'malformed output event on line {number}')
        if action == 'start' and name is None and not started:
            started = True
        elif not started:
            raise FixtureError('test evidence has no package start')
        elif name is not None:
            if not isinstance(name, str) or name.split('/')[0] not in expected:
                raise FixtureError(f'unselected test event: {name!r}')
            if action == 'run' and name not in states:
                states[name] = 'run'
            elif action == 'pass' and states.get(name) == 'run':
                states[name] = 'pass'
            elif action in ('output', 'pause', 'cont') and states.get(name) == 'run':
                pass
            else:
                raise FixtureError(f'invalid test lifecycle: {action} {name}')
        elif action == 'pass':
            passed = True
        elif action != 'output':
            raise FixtureError(f'invalid package event: {action}')
    missing = required - set(states)
    unfinished = [name for name, state in states.items() if state != 'pass']
    if not started or not passed or missing or unfinished:
        raise FixtureError(f'incomplete execution; missing={sorted(missing)}, unfinished={unfinished}')


def run_command(command, *, root, environment, timeout):
    """Bound the whole process group, including fixture controller/bridge children."""
    if timeout <= 0:
        raise FixtureError('installed dispatcher deadline expired')
    with tempfile.TemporaryFile(mode='w+', encoding='utf-8') as evidence:
        with subprocess.Popen(command, cwd=root, env=environment, stdout=evidence,
                              start_new_session=True, umask=0o022) as process:
            try:
                code = process.wait(timeout=timeout)
            except subprocess.TimeoutExpired as error:
                os.killpg(process.pid, signal.SIGKILL)
                process.wait()
                raise FixtureError('installed dispatcher command timed out') from error
        evidence.seek(0)
        output = evidence.read()
    print(output, end='', flush=True)
    if code:
        raise FixtureError(f'installed dispatcher command exited {code}')
    return output


def run_fixtures(root=ROOT, timeout=900):
    environment = dict(os.environ, GOMAXPROCS='2', GOFLAGS='-mod=readonly',
                       GOENV='off', GOWORK='off', GOTOOLCHAIN='local')
    # These flags belong only to go test, never release or consumer artifact builds.
    command = ['go', 'test', '-p', '1', '-count=1', '-timeout=10m',
               '-ldflags', LDFLAGS, './pkg/controller']
    deadline = time.monotonic() + timeout
    listed = run_command(command + ['-list', PATTERN], root=root,
                         environment=environment, timeout=deadline - time.monotonic())
    expected = discover_tests(listed)
    output = run_command(command + ['-json', '-run', PATTERN], root=root,
                         environment=environment, timeout=deadline - time.monotonic())
    verify_events(output, expected)
    print(f'Installed dispatcher gate passed: {len(expected)} fixtures; no skipped subtests.')


if __name__ == '__main__':
    try:
        run_fixtures()
    except (FixtureError, OSError) as error:
        print(f'Installed dispatcher gate failed: {error}', file=sys.stderr)
        sys.exit(1)
