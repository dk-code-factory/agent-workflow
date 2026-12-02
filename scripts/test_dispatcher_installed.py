"""False-green evidence and bounded subprocess checks without building Go."""
import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import dispatcher_installed as gate


def event(action, name=None, **extra):
    result = {'Package': gate.PACKAGE, 'Action': action, **extra}
    if name is not None:
        result['Test'] = name
    return result


def passing_events(names=gate.REQUIRED):
    events = [event('start')]
    for name in names:
        events += [event('run', name), event('output', name, Output='fixture ran\n'),
                   event('pass', name)]
    return events + [event('pass')]


def encode(events):
    return ''.join(json.dumps(item) + '\n' for item in events)


def listing(names=gate.REQUIRED):
    return '\n'.join(names) + f'\nok  \t{gate.PACKAGE}\t0.001s\n'


class DispatcherInstalledGateTests(unittest.TestCase):
    def test_real_execution_and_passing_nested_children_are_accepted(self):
        events = passing_events()
        parent = gate.REQUIRED[0]
        events[2:2] = [event('run', parent + '/codex/validation'),
                       event('pass', parent + '/codex/validation')]
        gate.verify_events(encode(events), gate.discover_tests(listing()))

    def test_empty_missing_duplicate_and_malformed_discovery_fail(self):
        for output in ('', listing(gate.REQUIRED[1:]), listing(gate.REQUIRED * 2),
                       listing() + 'unexpected\n', '\n'.join(gate.REQUIRED)):
            with self.subTest(output=output), self.assertRaises(gate.FixtureError):
                gate.discover_tests(output)

    def test_related_fixtures_are_required_when_discovered(self):
        names = gate.REQUIRED + gate.RELATED
        expected = gate.discover_tests(listing(names))
        self.assertEqual(expected, list(names))
        with self.assertRaises(gate.FixtureError):
            gate.verify_events(encode(passing_events()), expected)
        events = passing_events(names)
        parent = gate.RELATED[1]
        for child in gate.REQUIRED_CHILDREN[parent]:
            index = events.index(event('pass', parent))
            events[index:index] = [event('run', f'{parent}/{child}'),
                                  event('pass', f'{parent}/{child}')]
        gate.verify_events(encode(events), expected)
        for child in gate.REQUIRED_CHILDREN[parent]:
            reduced = [item for item in events if item.get('Test') != f'{parent}/{child}']
            with self.subTest(child=child), self.assertRaises(gate.FixtureError):
                gate.verify_events(encode(reduced), expected)

    def test_successful_wrapper_with_missing_or_skipped_tests_fails(self):
        parent = gate.REQUIRED[0]
        streams = [passing_events(gate.REQUIRED[1:]),
                   [event('start'), event('pass')],
                   [event('start'), event('skip')]]
        top_skip = passing_events()
        top_skip[3] = event('skip', parent)
        streams.append(top_skip)
        for action in ('skip', 'fail'):
            child_skip = passing_events()
            child_skip[2:2] = [event('run', parent + '/codex/validation'),
                              event(action, parent + '/codex/validation')]
            streams.append(child_skip)
        for events in streams:
            with self.subTest(events=events), self.assertRaises(gate.FixtureError):
                gate.verify_events(encode(events), gate.REQUIRED)

    def test_truncated_contradictory_and_malformed_evidence_fails(self):
        good = passing_events()
        parent = gate.REQUIRED[0]
        unfinished = good.copy()
        unfinished[2:2] = [event('run', parent + '/unfinished')]
        wrong_package = good.copy()
        wrong_package[0] = {'Action': 'start', 'Package': 'other/package'}
        cases = ['', 'null\n', '[]\n', '{\n', '\n', encode(good[:-1]),
                 encode(good[1:]), encode(unfinished), encode(wrong_package),
                 encode([event('start'), event('pass', parent)]),
                 encode(good + [event('pass')]),
                 encode([event('start'), event('output', Output=3)]),
                 encode([event('start'), event('run', 'Unselected')]),
                 encode([event('start'), event('run', [])]),
                 encode([event('start'), event('unknown')])]
        for output in cases:
            with self.subTest(output=output), self.assertRaises(gate.FixtureError):
                gate.verify_events(output, gate.REQUIRED)

    def test_runner_discovers_then_executes_only_test_binaries_with_synthetic_identity(self):
        with patch.object(gate, 'run_command', side_effect=[listing(), encode(passing_events())]) as run:
            with contextlib.redirect_stdout(io.StringIO()):
                gate.run_fixtures()
        self.assertEqual(run.call_count, 2)
        for call in run.call_args_list:
            command = call.args[0]
            self.assertEqual(command[:2], ['go', 'test'])
            self.assertIn('-ldflags', command)
            self.assertIn(gate.LDFLAGS, command)
            self.assertEqual(call.kwargs['environment']['GOMAXPROCS'], '2')
            self.assertEqual(call.kwargs['environment']['GOFLAGS'], '-mod=readonly')
            self.assertGreater(call.kwargs['timeout'], 0)
        self.assertEqual(run.call_args_list[0].args[0][-2:], ['-list', gate.PATTERN])
        self.assertEqual(run.call_args_list[1].args[0][-3:], ['-json', '-run', gate.PATTERN])

    def test_runner_rejects_false_green_stream(self):
        with patch.object(gate, 'run_command', side_effect=[listing(), encode([event('start'), event('pass')])]):
            with self.assertRaises(gate.FixtureError):
                gate.run_fixtures()

    def test_nonzero_exit_fails_even_with_passing_evidence(self):
        program = 'import sys; print(' + repr(encode(passing_events())) + '); sys.exit(7)'
        with contextlib.redirect_stdout(io.StringIO()), self.assertRaisesRegex(gate.FixtureError, 'exited 7'):
            gate.run_command([sys.executable, '-c', program], root=gate.ROOT,
                             environment=os.environ.copy(), timeout=5)

    def test_timeout_kills_fixture_descendants(self):
        with tempfile.TemporaryDirectory() as temporary:
            marker = Path(temporary) / 'survived'
            child = f'import time; from pathlib import Path; time.sleep(.3); Path({str(marker)!r}).touch()'
            parent = ('import subprocess, sys, time; '
                      f'subprocess.Popen([sys.executable, "-c", {child!r}]); time.sleep(60)')
            with self.assertRaisesRegex(gate.FixtureError, 'timed out'):
                gate.run_command([sys.executable, '-c', parent], root=gate.ROOT,
                                 environment=os.environ.copy(), timeout=.15)
            time.sleep(.4)
            self.assertFalse(marker.exists())

    def test_expired_deadline_does_not_start_command(self):
        with patch.object(gate.subprocess, 'Popen') as start:
            with self.assertRaises(gate.FixtureError):
                gate.run_command(['not-started'], root=gate.ROOT,
                                 environment=os.environ.copy(), timeout=0)
        start.assert_not_called()


if __name__ == '__main__':
    unittest.main()
