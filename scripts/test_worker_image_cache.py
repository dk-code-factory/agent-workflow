"""Offline BuildKit cache command, ownership and recovery checks."""
import hashlib
import io
import json
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]


class WorkerImageCacheTests(unittest.TestCase):
    def build(self, directory, cache, *, fail=False, runtime='docker', captured=None):
        pins = json.loads((ROOT / 'images/pins.json').read_text())
        image = 'sha256:' + 'a' * 64
        calls = [] if captured is None else captured
        labels = {'agent-workflow.guardian-protocol': pins['guardian_protocol'],
                  'agent-workflow.bridge-protocol': pins['bridge_protocol'],
                  'agent-workflow.claude-sdk': pins['claude_sdk'],
                  'agent-workflow.codex-cli': pins['codex_cli'],
                  'agent-workflow.npm-cli': pins['npm_cli']}
        def run(command, **kwargs):
            calls.append(command)
            if command[:3] == ['docker', 'buildx', 'build']:
                config = Path(kwargs['env']['DOCKER_CONFIG'])
                self.assertEqual(json.loads((config / 'config.json').read_text()), {'auths': {}})
                if fail:
                    raise subprocess.CalledProcessError(1, command)
                export = command[command.index('--cache-to') + 1]
                destination = Path(next(value[5:] for value in export.split(',') if value.startswith('dest=')))
                destination.mkdir()
                (destination / 'index.json').write_text('{"schemaVersion":2,"fixture":"new"}')
                Path(command[command.index('--iidfile') + 1]).write_text(image)
            elif command[1] == 'save':
                Path(command[command.index('--output') + 1]).write_bytes(b'fixture archive')
            elif command[:3] not in (['docker', 'buildx', 'create'], ['docker', 'buildx', 'rm']):
                self.fail('unexpected command: ' + repr(command))
            return subprocess.CompletedProcess(command, 0)
        def check_output(command, **kwargs):
            if command[0] == 'git':
                return '1234567890'
            self.assertEqual(command, ['docker', 'image', 'inspect', image])
            return json.dumps([{'Config': {'Labels': labels, 'User': '65532:65532'}}])
        argv = ['build-worker-image.py', '--runtime', runtime, '--arch', 'amd64',
                '--output', str(directory / 'dist'), '--build-cache', str(cache)]
        with patch.object(sys, 'argv', argv), patch('subprocess.run', side_effect=run), \
                patch('subprocess.check_output', side_effect=check_output), \
                patch('sys.stdout', new=io.StringIO()):
            runpy.run_path(str(ROOT / 'scripts/build-worker-image.py'), run_name='__main__')
        return calls

    def test_cold_then_warm_cache_preserves_image_validation_and_archive(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            cache = directory / 'cache with spaces'
            cold = self.build(directory, cache)
            build = next(command for command in cold if command[:3] == ['docker', 'buildx', 'build'])
            self.assertNotIn('--cache-from', build)
            self.assertIn('--cache-to', build)
            self.assertEqual(cold[0][:3], ['docker', 'buildx', 'create'])
            self.assertEqual(cold[-2][:4], ['docker', 'buildx', 'rm', '--force'])
            self.assertTrue((cache / 'current/index.json').is_file())
            warm = self.build(directory, cache)
            build = next(command for command in warm if command[:3] == ['docker', 'buildx', 'build'])
            self.assertEqual(build[build.index('--cache-from') + 1], 'type=local,src=' + str(cache / 'current'))
            report = json.loads((directory / 'dist/worker-linux-amd64.json').read_text())
            self.assertEqual(report['archive_sha256'], hashlib.sha256(b'fixture archive').hexdigest())
            self.assertEqual(sorted(path.name for path in cache.iterdir()), ['agent-workflow-build-cache.json', 'current'])

    def test_failed_build_retains_previous_export_and_removes_owned_builder(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            cache = directory / 'cache'
            self.build(directory, cache)
            before = (cache / 'current/index.json').read_bytes()
            calls = []
            with self.assertRaises(subprocess.CalledProcessError):
                self.build(directory, cache, fail=True, captured=calls)
            self.assertEqual(calls[-1][:4], ['docker', 'buildx', 'rm', '--force'])
            self.assertEqual(calls[0][calls[0].index('--name') + 1], calls[-1][-1])
            self.assertEqual((cache / 'current/index.json').read_bytes(), before)
            self.assertEqual(sorted(path.name for path in cache.iterdir()), ['agent-workflow-build-cache.json', 'current'])

    def test_unowned_directory_and_symlinked_current_are_preserved(self):
        for kind in ('unowned', 'symlink'):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as temporary:
                directory = Path(temporary)
                cache = directory / 'cache'
                cache.mkdir()
                sentinel = directory / 'unrelated'
                sentinel.write_text('preserve')
                if kind == 'unowned':
                    (cache / 'keep').write_text('preserve')
                else:
                    (cache / 'agent-workflow-build-cache.json').write_text('{"schema":1}\n')
                    (cache / 'current').symlink_to(sentinel)
                with self.assertRaises(SystemExit):
                    self.build(directory, cache)
                self.assertEqual(sentinel.read_text(), 'preserve')

    def test_podman_rejects_docker_only_cache_before_build(self):
        with tempfile.TemporaryDirectory() as temporary, patch('sys.stderr'):
            directory = Path(temporary)
            with self.assertRaises(SystemExit) as error:
                self.build(directory, directory / 'cache', runtime='podman')
            self.assertEqual(error.exception.code, 2)
            self.assertFalse((directory / 'dist').exists())


if __name__ == '__main__':
    unittest.main()
