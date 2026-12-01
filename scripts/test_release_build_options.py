"""Reject unsafe build scheduling before output or compiler work."""
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class ReleaseBuildOptionsTests(unittest.TestCase):
    def test_invalid_worker_counts_and_duplicate_targets_create_no_output(self):
        script = Path(__file__).with_name('build-release.py')
        for arguments, diagnostic in [
            (['--jobs', '0'], '--jobs must be positive'),
            (['--jobs', '-1'], '--jobs must be positive'),
            (['--platform', 'linux/amd64', '--platform', 'linux/amd64', '--jobs', '2'], '--platform must be unique'),
        ]:
            with self.subTest(arguments=arguments), tempfile.TemporaryDirectory() as directory:
                output = Path(directory) / 'must-not-exist'
                result = subprocess.run([sys.executable, str(script), '--output', str(output), *arguments],
                                        capture_output=True, text=True, timeout=10)
                self.assertEqual(result.returncode, 2)
                self.assertIn(diagnostic, result.stderr)
                self.assertFalse(output.exists())


if __name__ == '__main__':
    unittest.main()
