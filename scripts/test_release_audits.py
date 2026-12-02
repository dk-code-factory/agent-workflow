"""Deterministic audit scheduling and failure checks; no registry requests."""
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
import threading
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('release_audits', Path(__file__).with_name('audit-release.py'))
audits = importlib.util.module_from_spec(spec)
spec.loader.exec_module(audits)


class AuditTests(unittest.TestCase):
    def test_bounded_overlap_keeps_every_report_and_failure_in_inventory_order(self):
        barrier = threading.Barrier(2)
        lock = threading.Lock()
        active, maximum, calls = 0, 0, []

        def run(command, *, cwd, stdout, stderr, text):
            nonlocal active, maximum
            with lock:
                active += 1
                maximum = max(maximum, active)
                calls.append(command)
            try:
                barrier.wait(timeout=5)
                stdout.write(json.dumps({'command': command}))
                return subprocess.CompletedProcess(command, 1 if command[0] == 'go' else 0,
                                                   stderr='diagnostic' * 1000)
            finally:
                with lock:
                    active -= 1

        with tempfile.TemporaryDirectory() as directory, \
                patch.object(audits.subprocess, 'run', side_effect=run), \
                patch.object(audits.subprocess, 'check_output', return_value='go fixture\n'):
            root = Path(directory)
            summary = audits.run_audits(root, root / 'reports', 2)
            self.assertEqual(maximum, 2)
            self.assertEqual(len(calls), 4)
            self.assertEqual([item['command'] for item in summary['reports']],
                             [command for _, command in audits.COMMANDS])
            self.assertFalse(summary['all_checks_passed'])
            self.assertEqual([item['exit_code'] for item in summary['reports']], [0, 1, 0, 0])
            for item in summary['reports']:
                self.assertEqual(len(item['diagnostics']), 4096)
                self.assertEqual(json.loads((root / 'reports' / item['file']).read_text())['command'], item['command'])
            self.assertEqual(json.loads((root / 'reports/vulnerability-summary.json').read_text()), summary)

    def test_launch_failure_does_not_omit_other_audits(self):
        def run(command, **kwargs):
            if command[0] == 'npm':
                raise FileNotFoundError('missing npm fixture')
            return subprocess.CompletedProcess(command, 0, stderr='')
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(audits.subprocess, 'run', side_effect=run) as calls, \
                patch.object(audits.subprocess, 'check_output', return_value='go fixture\n'):
            summary = audits.run_audits(Path(directory), Path(directory), 4)
            self.assertEqual(calls.call_count, 4)
            self.assertFalse(summary['all_checks_passed'])
            self.assertEqual([item['exit_code'] for item in summary['reports']], [127, 0, 127, 127])
            self.assertIn('missing npm fixture', summary['reports'][0]['diagnostics'])

    def test_cli_success_failure_and_invalid_bounds(self):
        for passed in (True, False):
            with patch.object(audits, 'run_audits', return_value={'all_checks_passed': passed}) as run, \
                    patch('builtins.print'):
                self.assertEqual(audits.main(['--jobs', '1']), 0 if passed else 1)
                self.assertEqual(run.call_args.args[2], 1)
        for jobs in ('0', '-1', 'invalid'):
            with self.subTest(jobs=jobs), patch.object(audits, 'run_audits') as run, \
                    patch('sys.stderr'), self.assertRaises(SystemExit) as error:
                audits.main(['--jobs', jobs])
            self.assertEqual(error.exception.code, 2)
            run.assert_not_called()


if __name__ == '__main__':
    unittest.main()
