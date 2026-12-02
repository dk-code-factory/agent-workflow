"""Offline checks for complete timing proposal artifacts."""
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import propose_test_timings as proposals


class TimingProposalTests(unittest.TestCase):
    def fixture(self, directory):
        root = Path(directory)
        source, reports, output = root / 'source', root / 'reports', root / 'proposal'
        (source / 'scripts').mkdir(parents=True)
        original = {'packages': {package: {'TestOld': 1} for package in proposals.PACKAGES}}
        (source / 'scripts/race-test-durations.json').write_text(json.dumps(original))
        shutil.copyfile(Path(__file__).with_name('refresh_test_timings.py'), source / 'scripts/refresh_test_timings.py')
        for index, package in enumerate(sorted(proposals.PACKAGES)):
            report = reports / str(index) / 'race-timings.json'
            report.parent.mkdir(parents=True)
            report.write_text(json.dumps({'package': package, 'returncode': 0, 'selected': ['TestA'],
                                          'results': {'TestA': {'action': 'pass', 'elapsed': index + 1}}}))
        return source, reports, output

    def test_proposal_uses_measured_validator_and_keeps_checkout_unchanged(self):
        with tempfile.TemporaryDirectory() as directory:
            source, reports, output = self.fixture(directory)
            original = (source / 'scripts/race-test-durations.json').read_bytes()
            def validate(command, *, cwd, check):
                self.assertEqual(cwd, source)
                self.assertTrue(check)
                self.assertEqual(command[1], str(source / 'scripts/refresh_test_timings.py'))
                inventory = Path(command[command.index('--inventory') + 1])
                self.assertEqual(inventory.parent, output)
                self.assertEqual(len([item for item in command if item.endswith('/race-timings.json')]), 3)
                inventory.write_text('{"validated": true}\n')
                return subprocess.CompletedProcess(command, 0)
            with patch.object(proposals.subprocess, 'run', side_effect=validate):
                proposal = proposals.propose(source, reports, output, 'a' * 40,
                                             'https://github.com/dk-code-factory/agent-workflow/actions/runs/1')
            self.assertEqual(proposal['reports'], 3)
            self.assertEqual(json.loads((output / 'race-test-durations.json').read_text()), {'validated': True})
            self.assertEqual((source / 'scripts/race-test-durations.json').read_bytes(), original)
            self.assertEqual(json.loads((output / 'proposal.json').read_text()), proposal)

    def test_missing_package_and_failed_validation_cannot_publish_proposal(self):
        for failure in ('missing', 'validator'):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as directory:
                source, reports, output = self.fixture(directory)
                if failure == 'missing':
                    next(reports.rglob('race-timings.json')).unlink()
                with patch.object(proposals.subprocess, 'run', side_effect=subprocess.CalledProcessError(1, 'fixture')) as run:
                    with self.assertRaises(ValueError if failure == 'missing' else subprocess.CalledProcessError):
                        proposals.propose(source, reports, output, 'a' * 40,
                                          'https://github.com/dk-code-factory/agent-workflow/actions/runs/1')
                    if failure == 'missing':
                        run.assert_not_called()
                self.assertFalse((output / 'proposal.json').exists())

    def test_existing_proposal_is_preserved_instead_of_mixing_runs(self):
        with tempfile.TemporaryDirectory() as directory:
            source, reports, output = self.fixture(directory)
            output.mkdir()
            manifest = output / 'proposal.json'
            manifest.write_text('previous proposal')
            with patch.object(proposals.subprocess, 'run') as run, self.assertRaises(FileExistsError):
                proposals.propose(source, reports, output, 'a' * 40,
                                  'https://github.com/dk-code-factory/agent-workflow/actions/runs/1')
            run.assert_not_called()
            self.assertEqual(manifest.read_text(), 'previous proposal')


if __name__ == '__main__':
    unittest.main()
