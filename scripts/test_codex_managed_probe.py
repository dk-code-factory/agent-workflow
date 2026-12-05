"""Check probe launch paths without executing a provider or app-server."""
from contextlib import chdir
import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch


SPEC = importlib.util.spec_from_file_location('managed_probe', Path(__file__).with_name('codex_managed_probe.py'))
PROBE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(PROBE)


class ProbePaths(unittest.TestCase):
    def test_relative_output_anchors_home_and_workspace_at_the_caller(self):
        for relative in (True, False):
            with self.subTest(relative=relative), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary).resolve()
                build = root / 'build'
                build.mkdir()
                binary = build / 'fixture-binary'
                binary.write_bytes(b'never executed')
                (build / 'managed-binary.json').write_text(json.dumps({
                    'binary_path': str(binary), 'binary_sha256': PROBE.sha_file(binary), 'startup_argv': []}))
                output = root / 'probe-output'
                def launch(argv, **kwargs):
                    self.assertEqual(kwargs['cwd'], output / 'workspace')
                    for key, expected in [('HOME', output / 'home'), ('CODEX_HOME', output / 'home'), ('TMPDIR', output)]:
                        self.assertEqual(kwargs['env'][key], str(expected))
                        self.assertTrue(expected.is_dir())
                    raise RuntimeError('launch paths inspected')
                args = ['probe', '--build', str(build), '--output', 'probe-output' if relative else str(output)]
                with chdir(root), patch.object(sys, 'argv', args), patch.object(PROBE.subprocess, 'Popen', side_effect=launch) as spawn:
                    with self.assertRaisesRegex(RuntimeError, 'launch paths inspected'):
                        PROBE.main()
                spawn.assert_called_once()
                self.assertTrue(spawn.call_args.kwargs['stderr'].closed)
                self.assertFalse(json.loads((output / 'receipt.json').read_text())['passed'])


if __name__ == '__main__':
    unittest.main()
