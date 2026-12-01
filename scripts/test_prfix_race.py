import os
import json
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from contextlib import redirect_stdout
from io import StringIO
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

from prfix_race import load_durations, main, parse_tests, run_pattern, run_selected, select_tests

ROOT = Path(__file__).resolve().parents[1]


class PRFixRaceTests(unittest.TestCase):
    def test_discovery_warms_the_race_build_without_changing_execution_options(self):
        options = 'exitcode=42 halt_on_error=1'
        for selection in [['--all'], ['--shard', '0', '--list']]:
            with self.subTest(selection=selection):
                def run(command, **kwargs):
                    if '-list' in command:
                        return SimpleNamespace(stdout='TestA\nTestB\n')
                    pattern = command[command.index('-run') + 1]
                    return SimpleNamespace(returncode=7 if 'TestB' in pattern else 0)

                with patch.dict(os.environ, {'GORACE': options}), \
                        patch('sys.argv', ['prfix_race.py', '--shards', '2', *selection]), \
                        patch('prfix_race.subprocess.run', side_effect=run) as process, \
                        redirect_stdout(StringIO()):
                    self.assertEqual(main(), 7 if selection == ['--all'] else 0)
                    self.assertEqual(os.environ['GORACE'], options)
                discovery, *executions = process.call_args_list
                self.assertIn('-race', discovery.args[0])
                self.assertIn('-list', discovery.args[0])
                self.assertEqual(discovery.kwargs['env']['GORACE'],
                                 options + ' atexit_sleep_ms=0')
                self.assertTrue(all('env' not in call.kwargs for call in executions))

    def test_report_streams_output_and_records_top_level_passes_and_skips(self):
        events = [
            {'Action': 'output', 'Output': 'fixture output\n'},
            {'Action': 'pass', 'Test': 'TestA/child', 'Elapsed': 1.0},
            {'Action': 'pass', 'Test': 'TestA', 'Elapsed': 2.0},
            {'Action': 'skip', 'Test': 'TestB', 'Elapsed': 0},
        ]
        status, report, output, command = self.run_report(events, 0)
        self.assertEqual(status, 0)
        streamed, logged_report = output.split('RACE_TIMING_REPORT=', 1)
        self.assertEqual(streamed, 'fixture output\n')
        self.assertEqual(json.loads(logged_report), report)
        self.assertEqual(report['package'], './pkg/workflows')
        self.assertEqual(report['selected'], ['TestA', 'TestB'])
        self.assertEqual(report['results'], {
            'TestA': {'action': 'pass', 'elapsed': 2.0},
            'TestB': {'action': 'skip', 'elapsed': 0},
        })
        self.assertIn('-json', command)
        self.assertIn('-race', command)
        self.assertIn('-count=1', command)
        self.assertIn('120m', command)

    def test_report_preserves_failure_and_rejects_missing_or_failed_success_events(self):
        cases = [
            ([{'Action': 'pass', 'Test': 'TestA', 'Elapsed': 1}], 1),
            ([{'Action': 'pass', 'Test': 'TestA', 'Elapsed': 1}], 0),
            ([{'Action': 'pass', 'Test': 'TestA', 'Elapsed': 1},
              {'Action': 'fail', 'Test': 'TestB', 'Elapsed': 1}], 0),
        ]
        for events, code in cases:
            with self.subTest(events=events, code=code):
                status, report, output, _ = self.run_report(events, code)
                self.assertNotEqual(status, 0)
                self.assertEqual(report['returncode'], status)
                self.assertEqual(json.loads(output.split('RACE_TIMING_REPORT=', 1)[1]), report)

    def run_report(self, events, code):
        process = MagicMock()
        process.__enter__.return_value = process
        process.stdout = iter(json.dumps(event) + '\n' for event in events)
        process.wait.return_value = code
        with tempfile.TemporaryDirectory() as directory, \
                patch('prfix_race.subprocess.Popen', return_value=process) as run, \
                redirect_stdout(StringIO()) as output:
            path = Path(directory) / 'reports' / 'shard.json'
            status = run_selected(['TestA', 'TestB'], './pkg/workflows', path)
            return status, json.loads(path.read_text()), output.getvalue(), run.call_args.args[0]

    def test_every_discovered_case_runs_in_exactly_one_shard(self):
        names = parse_tests('TestZ\nExampleOutput\nFuzzInput\nTestA\nTestAA\nTestB\nTestC\nTestD\nTestE\nok  package 0.1s\n')
        for shards in [1, 4, 8]:
            with self.subTest(shards=shards):
                groups = [select_tests(names, shard, shards) for shard in range(shards)]
                self.assertEqual(sorted(name for group in groups for name in group), names)
                for group in groups:
                    pattern = re.compile(run_pattern(group))
                    self.assertEqual([name for name in names if pattern.search(name)], group)
                    self.assertIsNone(pattern.search('TestAExtra'))

    def test_weighted_shards_balance_heavy_tests_and_include_new_tests_once(self):
        names = ['TestA', 'TestB', 'TestC', 'TestD', 'TestNew']
        durations = {'TestA': 100, 'TestB': 100, 'TestC': 1, 'TestD': 1}
        groups = [select_tests(names, index, 2, durations) for index in range(2)]
        self.assertEqual(sorted(name for group in groups for name in group), names)
        self.assertEqual(len({name for group in groups for name in group}), len(names))
        self.assertNotEqual(next(i for i, group in enumerate(groups) if 'TestA' in group),
                            next(i for i, group in enumerate(groups) if 'TestB' in group))
        loads = [sum(durations.get(name, 1) for name in group) for group in groups]
        self.assertLessEqual(max(loads) - min(loads), 1)
        self.assertEqual(groups, [select_tests(list(reversed(names)), index, 2, durations)
                                  for index in range(2)])
        for shards in [1, 4, 5]:
            selected = [select_tests(names, index, shards, durations) for index in range(shards)]
            self.assertTrue(all(selected))
            self.assertEqual(sorted(name for group in selected for name in group), names)

    def test_timing_inventory_rejects_invalid_costs(self):
        import json
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'timings.json'
            for value in [-1, 0, float('inf'), float('nan'), True, '1', None]:
                path.write_text(json.dumps({'packages': {'./pkg/prfix': {'TestA': value}}}))
                with self.subTest(value=value), self.assertRaises(ValueError):
                    load_durations(path, './pkg/prfix')

    def test_discovery_fails_closed(self):
        for output in ['', 'ok  package 0.1s\n', 'TestA\nTestA\n', 'TestA\nFAIL\n']:
            with self.subTest(output=output), self.assertRaises(ValueError):
                parse_tests(output)

    def test_invalid_or_empty_shards_are_rejected(self):
        for shard, shards in [(-1, 1), (1, 1), (0, 0), (0, 2)]:
            with self.subTest(shard=shard, shards=shards), self.assertRaises(ValueError):
                select_tests(['TestA'], shard, shards)

    def test_all_shards_finish_and_preserve_failure(self):
        def run(command, **kwargs):
            if '-list' in command:
                return SimpleNamespace(stdout='TestA\nTestB\nTestC\nTestD\n')
            pattern = command[command.index('-run') + 1]
            return SimpleNamespace(returncode=1 if 'TestB' in pattern else 0)

        with patch('sys.argv', ['prfix_race.py', '--all', '--shards', '4']), \
                patch('prfix_race.subprocess.run', side_effect=run) as process, \
                redirect_stdout(StringIO()):
            self.assertEqual(main(), 1)
        turns = [call.args[0] for call in process.call_args_list if '-run' in call.args[0]]
        self.assertEqual(len(turns), 4)
        patterns = [re.compile(command[command.index('-run') + 1]) for command in turns]
        for name in ['TestA', 'TestB', 'TestC', 'TestD']:
            self.assertEqual(sum(bool(pattern.search(name)) for pattern in patterns), 1)
        self.assertTrue(all('-race' in command and '-count=1' in command for command in turns))

    def test_local_cache_allows_reuse_without_changing_selection_or_race_checks(self):
        names = ['TestA', 'TestB', 'TestC', 'TestD']
        for selection in [['--shard', '1'], ['--all']]:
            with self.subTest(selection=selection):
                def run(command, **kwargs):
                    if '-list' in command:
                        return SimpleNamespace(stdout='\n'.join(names) + '\n')
                    pattern = command[command.index('-run') + 1]
                    return SimpleNamespace(returncode=7 if 'TestB' in pattern else 0)

                with patch('sys.argv', ['prfix_race.py', '--package', './pkg/workflows',
                                        '--shards', '4', '--cache', *selection]), \
                        patch('prfix_race.subprocess.run', side_effect=run) as process, \
                        redirect_stdout(StringIO()):
                    self.assertEqual(main(), 7)
                commands = [call.args[0] for call in process.call_args_list]
                executions = [command for command in commands if '-run' in command]
                self.assertEqual(len(executions), 4 if selection == ['--all'] else 1)
                self.assertTrue(all('-race' in command and '-count=1' not in command
                                    and '120m' in command for command in executions))
                patterns = [re.compile(command[command.index('-run') + 1])
                            for command in executions]
                selected = names if selection == ['--all'] else ['TestB']
                for name in names:
                    self.assertEqual(sum(bool(pattern.search(name)) for pattern in patterns),
                                     int(name in selected))

    def test_cached_timing_reports_are_rejected_before_discovery(self):
        with patch('sys.argv', ['prfix_race.py', '--shard', '0', '--shards', '4',
                                '--cache', '--report', 'report.json']), \
                patch('prfix_race.subprocess.run') as process, \
                self.assertRaises(SystemExit) as error:
            main()
        self.assertEqual(error.exception.code, 2)
        process.assert_not_called()
        with self.assertRaises(ValueError):
            run_selected(['TestA'], report='report.json', cache=True)

    def test_workflow_package_selection_reaches_discovery_and_every_execution(self):
        for selection in [['--shard', '1'], ['--all']]:
            with self.subTest(selection=selection):
                def run(command, **kwargs):
                    if '-list' in command:
                        return SimpleNamespace(stdout='TestA\nTestB\nTestC\nTestD\n')
                    return SimpleNamespace(returncode=1)

                with patch('sys.argv', ['prfix_race.py', '--package', './pkg/workflows',
                                        '--shards', '2', *selection]), \
                        patch('prfix_race.subprocess.run', side_effect=run) as process, \
                        redirect_stdout(StringIO()):
                    self.assertEqual(main(), 1)
                commands = [call.args[0] for call in process.call_args_list]
                self.assertTrue(all('./pkg/workflows' in command for command in commands))
                executions = [command for command in commands if '-run' in command]
                self.assertEqual(len(executions), 2 if selection == ['--all'] else 1)
                self.assertTrue(all('-race' in command and '-count=1' in command
                                    and '120m' in command for command in executions))


class MakeTestTargetTests(unittest.TestCase):
    portable_command = '-B -m unittest discover -s examples/pr-fix/tests -p test_*.py -v'
    workflow_command = 'scripts/prfix_race.py --package ./pkg/workflows --all --shards 4 --cache'
    shard_command = 'scripts/prfix_race.py --all --shards 4 --cache'

    def run_target(self, packages, discovery_exit=0, test_exit=0,
                   portable_exit=0, shard_exit=0, workflow_exit=0, target='test',
                   workflow_shards=4):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            go = root / 'go'
            go.write_text('''#!/bin/sh
printf '%s\\n' "$*" >> "$GO_CALLS"
printf 'go %s\\n' "$*" >> "$RUN_CALLS"
case "$1" in
    list) printf '%s' "$DISCOVERED_PACKAGES"; exit "$DISCOVERY_EXIT" ;;
    test) exit "$TEST_EXIT" ;;
esac
exit 1
''')
            go.chmod(0o755)
            python = root / 'python3'
            python.write_text('''#!/bin/sh
printf '%s\\n' "$*" >> "$PYTHON_CALLS"
printf 'python3 %s\\n' "$*" >> "$RUN_CALLS"
case "$1" in
    -B) exit "$PORTABLE_EXIT" ;;
    scripts/prfix_race.py)
        case "$*" in
            *--package*) exit "$WORKFLOW_TEST_EXIT" ;;
            *) exit "$SHARD_EXIT" ;;
        esac ;;
esac
exit 1
''')
            python.chmod(0o755)
            go_calls = root / 'go-calls'
            python_calls = root / 'python-calls'
            run_calls = root / 'run-calls'
            environment = dict(os.environ, PATH=f'{root}{os.pathsep}{os.environ["PATH"]}',
                               GO_CALLS=str(go_calls), PYTHON_CALLS=str(python_calls),
                               RUN_CALLS=str(run_calls), PORTABLE_EXIT=str(portable_exit),
                               SHARD_EXIT=str(shard_exit), WORKFLOW_TEST_EXIT=str(workflow_exit),
                               DISCOVERED_PACKAGES=packages, DISCOVERY_EXIT=str(discovery_exit),
                               TEST_EXIT=str(test_exit))
            command = ['make', '--no-print-directory', '-s', '-f', str(ROOT / 'Makefile'),
                       target, f'WORKFLOW_TEST_SHARDS={workflow_shards}']
            result = subprocess.run(command,
                                    cwd=root, env=environment, capture_output=True, text=True, timeout=10)
            return (result.returncode,
                    go_calls.read_text().splitlines() if go_calls.exists() else [],
                    python_calls.read_text().splitlines() if python_calls.exists() else [],
                    run_calls.read_text().splitlines() if run_calls.exists() else [])

    def test_package_discovery_failure_stops_before_go_tests_and_shards(self):
        for output in ['', 'example/root\nexample/root/pkg/prfix\n']:
            with self.subTest(output=output):
                status, calls, python, sequence = self.run_target(output, discovery_exit=1)
                self.assertNotEqual(status, 0)
                self.assertEqual(calls, ['list ./...'])
                self.assertEqual(python, [self.portable_command])
                self.assertEqual(sequence, ['python3 ' + self.portable_command, 'go list ./...'])

    def test_empty_package_selection_stops_before_go_tests_and_shards(self):
        for output in ['', 'example/root/pkg/prfix\n', 'example/root/pkg/workflows\n',
                       'example/root/pkg/prfix\nexample/root/pkg/workflows\n']:
            with self.subTest(output=output):
                status, calls, python, sequence = self.run_target(output)
                self.assertNotEqual(status, 0)
                self.assertEqual(calls, ['list ./...'])
                self.assertEqual(python, [self.portable_command])
                self.assertEqual(sequence, ['python3 ' + self.portable_command, 'go list ./...'])

    def test_success_runs_portable_then_non_prfix_packages_then_all_shards(self):
        status, calls, python, sequence = self.run_target('example/root\nexample/root/pkg/prfix\nexample/root/pkg/workflows\nexample/root/pkg/other\n')
        self.assertEqual(status, 0)
        self.assertEqual(calls, ['list ./...', 'test -race -timeout 90m example/root example/root/pkg/other'])
        self.assertEqual(python, [self.portable_command, self.workflow_command, self.shard_command])
        self.assertEqual(sequence, [
            'python3 ' + self.portable_command, 'go list ./...',
            'go test -race -timeout 90m example/root example/root/pkg/other',
            'python3 ' + self.workflow_command,
            'python3 ' + self.shard_command,
        ])

    def test_non_prfix_failure_stops_before_shards(self):
        status, calls, python, sequence = self.run_target('example/root\n', test_exit=1)
        self.assertNotEqual(status, 0)
        self.assertEqual(calls, ['list ./...', 'test -race -timeout 90m example/root'])
        self.assertEqual(python, [self.portable_command])
        self.assertEqual(sequence, [
            'python3 ' + self.portable_command, 'go list ./...',
            'go test -race -timeout 90m example/root',
        ])

    def test_core_runs_supporting_and_workflow_packages_without_prfix_shards(self):
        status, calls, python, sequence = self.run_target(
            'example/root\nexample/root/pkg/prfix\nexample/root/pkg/workflows\nexample/root/pkg/other\n', target='test-core')
        self.assertEqual(status, 0)
        self.assertEqual(calls, ['list ./...', 'test -race -timeout 90m example/root example/root/pkg/other'])
        self.assertEqual(python, [self.portable_command, self.workflow_command])
        self.assertEqual(sequence, [
            'python3 ' + self.portable_command, 'go list ./...',
            'go test -race -timeout 90m example/root example/root/pkg/other',
            'python3 ' + self.workflow_command,
        ])

    def test_workflow_failure_stops_before_prfix_shards(self):
        status, calls, python, sequence = self.run_target('example/root\n', workflow_exit=1)
        self.assertNotEqual(status, 0)
        self.assertEqual(calls, ['list ./...', 'test -race -timeout 90m example/root'])
        self.assertEqual(python, [self.portable_command, self.workflow_command])

    def test_local_workflow_concurrency_can_be_reduced(self):
        status, calls, python, sequence = self.run_target(
            'example/root\n', target='test-core', workflow_shards=1)
        self.assertEqual(status, 0)
        self.assertEqual(calls, ['list ./...', 'test -race -timeout 90m example/root'])
        self.assertEqual(python, [self.portable_command,
                                 self.workflow_command.replace('--shards 4', '--shards 1')])

    def test_make_fixture_default_does_not_inherit_local_concurrency(self):
        with patch.dict(os.environ, {'WORKFLOW_TEST_SHARDS': '1'}):
            status, calls, python, sequence = self.run_target(
                'example/root\n', target='test-core')
        self.assertEqual(status, 0)
        self.assertEqual(python, [self.portable_command, self.workflow_command])

    def test_ci_support_excludes_both_independently_sharded_packages(self):
        status, calls, python, sequence = self.run_target(
            'example/root\nexample/root/pkg/prfix\nexample/root/pkg/workflows\n', target='test-support')
        self.assertEqual(status, 0)
        self.assertEqual(calls, ['list ./...', 'test -race -timeout 90m example/root'])
        self.assertEqual(python, [self.portable_command])

    def test_portable_failure_stops_before_package_discovery_and_go_suites(self):
        status, calls, python, sequence = self.run_target('example/root\n', portable_exit=1)
        self.assertNotEqual(status, 0)
        self.assertEqual(calls, [])
        self.assertEqual(python, [self.portable_command])
        self.assertEqual(sequence, ['python3 ' + self.portable_command])

    def test_shard_failure_is_preserved_after_successful_prerequisites(self):
        status, calls, python, sequence = self.run_target('example/root\n', shard_exit=1)
        self.assertNotEqual(status, 0)
        self.assertEqual(calls, ['list ./...', 'test -race -timeout 90m example/root'])
        self.assertEqual(python, [self.portable_command, self.workflow_command, self.shard_command])
        self.assertEqual(sequence, [
            'python3 ' + self.portable_command, 'go list ./...',
            'go test -race -timeout 90m example/root', 'python3 ' + self.workflow_command,
            'python3 ' + self.shard_command,
        ])


if __name__ == '__main__':
    unittest.main()
