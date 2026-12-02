"""Release E2E orchestration rejection tests. All providers/APIs/runtimes are fake."""
import copy
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import time
import unittest
from unittest.mock import patch

import release_e2e as e2e
import release_certification as cert
import release_runtime as runtime
from test_release import module

environments = module('release-environments')
gate = module('validate-release')


class FakeRuntimeHost:
    """Model only fixture-owned links, daemon PIDs, and daemon firewall state."""
    def __init__(self, root):
        self.root = root
        self.bridges = {}
        self.processes = {}
        self.firewall = set()
        self.calls = []
        self.fail = None
        self.next_pid = 200
        self.clock = 0
        self.info_timeouts = 0
        self.info_never_ready = False
        self.probe_timeouts = []
        self.separate_launcher = False
        self.socket_ready = True
        self.daemon_log = b''
        self.runroots = set()

    def path(self, value):
        value = str(value)
        return self.root / value.lstrip('/') if value.startswith('/proc/') else Path(value)

    def run(self, command, **kwargs):
        self.calls.append(command)
        if command[:4] == ['sudo', 'ip', 'link', 'add']:
            bridge = command[5]
            if bridge in self.bridges:
                raise subprocess.CalledProcessError(2, command)
            self.bridges[bridge] = {'address': None, 'up': False}
        elif command[:4] == ['sudo', 'ip', 'address', 'add']:
            if self.fail == 'address':
                raise subprocess.CalledProcessError(2, command)
            self.bridges[command[-1]]['address'] = command[4]
        elif command[:4] == ['sudo', 'ip', 'link', 'set']:
            if self.fail == 'up':
                raise subprocess.CalledProcessError(2, command)
            self.bridges[command[5]]['up'] = True
        elif command[:4] == ['sudo', 'ip', 'link', 'delete']:
            bridge = command[-1]
            if any(p['running'] and p['bridge'] == bridge for p in self.processes.values()):
                raise AssertionError('bridge deleted before daemon shutdown')
            del self.bridges[bridge]
        elif command[:3] == ['sudo', 'kill', '-TERM'] or command[:2] == ['kill', '-TERM']:
            if self.fail == 'stop':
                raise subprocess.CalledProcessError(1, command)
            pid = int(command[-1])
            self.processes[pid]['running'] = False
            self.firewall.discard(pid)
            self.path('/proc/' + str(pid) + '/cmdline').unlink()
        elif command in [['docker', 'info'], ['podman', 'info']]:
            self.probe_timeouts.append(kwargs['timeout'])
            if self.info_timeouts or self.info_never_ready:
                if self.info_timeouts:
                    self.info_timeouts -= 1
                self.clock += kwargs['timeout']
                raise subprocess.TimeoutExpired(command, kwargs['timeout'])
            endpoint = kwargs['env']['DOCKER_HOST' if command[0] == 'docker' else 'CONTAINER_HOST']
            ready = any(p['running'] and p['endpoint'] == endpoint for p in self.processes.values())
            return subprocess.CompletedProcess(command, 0 if ready else 1)
        elif command[:3] == ['sudo', 'rm', '-rf'] and command[-1] in self.runroots:
            if any(p['running'] and p['runroot'] == command[-1] for p in self.processes.values()):
                raise AssertionError('Podman runroot deleted before shutdown')
            shutil.rmtree(command[-1])
        return subprocess.CompletedProcess(command, 0)

    def popen(self, command, **kwargs):
        self.calls.append(command)
        kwargs['stdout'].write(self.daemon_log)
        if '--bridge' in command and '--bip' in command:
            raise AssertionError('Docker rejects --bridge with --bip')
        bridge = command[command.index('--bridge') + 1] if '--bridge' in command else None
        if bridge is not None and self.bridges[bridge] != {'address': '172.29.0.1/24', 'up': True}:
            raise AssertionError('bridge was not configured before daemon startup')
        pid = self.next_pid
        self.next_pid += 1
        if bridge is not None:
            runroot = None
            pidfile = Path(command[command.index('--pidfile') + 1])
            root = pidfile.parent
            endpoint = command[command.index('--host') + 1]
            pidfile.write_text(str(pid))
        else:
            root = Path(command[command.index('--root') + 1]).parent
            endpoint = command[-1]
            runroot = Path(command[command.index('--runroot') + 1])
            if len(os.fsencode(runroot)) > 50 or not runroot.is_dir():
                raise AssertionError('Podman needs a private short runroot before startup')
        if self.socket_ready:
            Path(endpoint.removeprefix('unix://')).touch()
        cmdline = self.path('/proc/' + str(pid) + '/cmdline')
        cmdline.parent.mkdir(parents=True)
        cmdline.write_bytes(('runtime\0' + str(root)).encode())
        self.processes[pid] = {'running': self.fail != 'start', 'bridge': bridge, 'endpoint': endpoint, 'runroot': str(runroot) if runroot is not None else None}
        if self.fail != 'start':
            self.firewall.add(pid)
        else:
            cmdline.unlink()
        host = self
        class Process:
            def poll(self):
                return None if host.processes[pid]['running'] else 1
        process = Process()
        process.pid = pid + 1000 if self.separate_launcher else pid
        if self.separate_launcher:
            launcher = self.path('/proc/' + str(process.pid) + '/cmdline')
            launcher.parent.mkdir(parents=True)
            launcher.write_bytes(b'sudo-monitor\0')
        return process


class RuntimeStartupTests(unittest.TestCase):
    def fake_host(self, directory):
        import contextlib
        host = FakeRuntimeHost(Path(directory))
        stack = contextlib.ExitStack()
        stack.enter_context(patch.object(runtime.subprocess, 'run', side_effect=host.run))
        stack.enter_context(patch.object(runtime.subprocess, 'Popen', side_effect=host.popen))
        stack.enter_context(patch.object(runtime.shutil, 'which', side_effect=lambda name: '/usr/bin/' + name))
        stack.enter_context(patch.object(runtime, 'Path', side_effect=host.path))
        mkdtemp = runtime.tempfile.mkdtemp
        def allocate(*args, **kwargs):
            path = mkdtemp(*args, **kwargs)
            if kwargs.get('prefix') == 'rp-':
                host.runroots.add(path)
                # Final safety net for tests which intentionally retain state.
                self.addCleanup(shutil.rmtree, path, True)
            return path
        stack.enter_context(patch.object(runtime.tempfile, 'mkdtemp', side_effect=allocate))
        return host, stack

    def test_podman_short_runroot_is_private_and_survives_control_restart(self):
        with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory(prefix='px-', dir='/tmp') as xdg:
            host, patches = self.fake_host(directory)
            unrelated = Path(xdg) / 'unrelated'
            unrelated.mkdir()
            with patches, patch.dict(os.environ, {'XDG_RUNTIME_DIR': xdg}), patch.object(runtime.os, 'getuid', return_value=1001):
                with runtime.DisposableRuntime(Path(directory), 'podman', {}) as fixture:
                    runroot = fixture.runroot
                    self.assertEqual(runroot.parent, Path(xdg))
                    self.assertLessEqual(len(os.fsencode(runroot)), 50)
                    self.assertEqual(runroot.stat().st_mode & 0o777, 0o700)
                    self.assertNotEqual(runroot, unrelated)
                    spec = fixture.root / 'service.json'
                    command = json.loads(spec.read_text())['command']
                    self.assertEqual(command[command.index('--runroot') + 1], str(runroot))
                    for option in ['--root', '--tmpdir', '--network-config-dir']:
                        self.assertIn(str(fixture.root), command[command.index(option) + 1])
                    marker = runroot / 'restart-state'
                    marker.write_text('private')
                    runtime.control(spec, 'stop')
                    self.assertEqual(marker.read_text(), 'private')
                    runtime.control(spec, 'start')
                    self.assertEqual(marker.read_text(), 'private')
                    self.assertEqual(len(host.runroots), 1)
                self.assertFalse(runroot.exists())
                self.assertTrue(unrelated.exists())

    def test_podman_long_multibyte_xdg_falls_back_to_short_tmp_runroot(self):
        with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory(prefix='\u00e9' * 17 + '-', dir='/tmp') as xdg:
            host, patches = self.fake_host(directory)
            self.assertLess(len(xdg), 38)
            self.assertGreater(len(os.fsencode(xdg)), 38)
            with patches, patch.dict(os.environ, {'XDG_RUNTIME_DIR': xdg}), patch.object(runtime.os, 'getuid', return_value=1001):
                with runtime.DisposableRuntime(Path(directory), 'podman', {}) as fixture:
                    runroot = fixture.runroot
                    self.assertEqual(runroot.parent, Path('/tmp'))
                    self.assertLessEqual(len(os.fsencode(runroot)), 50)
                self.assertFalse(runroot.exists())

    def test_podman_failed_shutdown_retains_runroot_and_fixture_state(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            with patches, patch.dict(os.environ, {'XDG_RUNTIME_DIR': directory}), patch.object(runtime.os, 'getuid', return_value=1001):
                fixture = runtime.DisposableRuntime(Path(directory), 'podman', {})
                with self.assertRaises(subprocess.CalledProcessError):
                    with fixture:
                        runroot = fixture.runroot
                        host.fail = 'stop'
                self.assertTrue(runroot.is_dir())
                self.assertTrue(fixture.root.is_dir())
                self.assertIs(fixture.runroot, runroot)
                self.assertFalse(any(c[:3] == ['sudo', 'rm', '-rf'] for c in host.calls))
                host.fail = None
                fixture.__exit__(None, None, None)
                self.assertFalse(runroot.exists())

    def test_podman_partial_startup_failure_removes_only_owned_runroot(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            host.fail = 'start'
            with patches, patch.dict(os.environ, {'XDG_RUNTIME_DIR': directory}), patch.object(runtime.os, 'getuid', return_value=1001):
                fixture = runtime.DisposableRuntime(Path(directory), 'podman', {})
                with self.assertRaisesRegex(ValueError, 'failed to start'):
                    fixture.__enter__()
                self.assertEqual(len(host.runroots), 1)
                self.assertTrue(all(not Path(path).exists() for path in host.runroots))
                self.assertIsNone(fixture.runroot)

    def test_startup_diagnostics_are_off_for_ordinary_fixtures(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            host.fail = 'start'
            host.daemon_log = b'ordinary fixture daemon details'
            with patches, patch('sys.stderr', new_callable=io.StringIO) as stderr:
                fixture = runtime.DisposableRuntime(Path(directory), 'docker', {})
                with self.assertRaisesRegex(ValueError, 'exit 1'):
                    fixture.__enter__()
                self.assertEqual(stderr.getvalue(), '')
                self.assertTrue(any(c[:3] == ['sudo', 'rm', '-rf'] for c in host.calls))

    def test_opted_in_startup_diagnostics_read_only_bounded_tail_before_cleanup(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            host.fail = 'start'
            host.daemon_log = b'old-prefix-must-be-omitted' + b'x' * 16384 + b'\nactual daemon failure\xff'
            reads = []
            class BoundedLog(io.BytesIO):
                def read(self, size=-1):
                    reads.append(size)
                    if not 0 < size <= 8192:
                        raise AssertionError('unbounded daemon log read')
                    return super().read(size)
            real_open = Path.open
            def open_log(path, mode='r', *args, **kwargs):
                if path.name == 'service.log' and mode == 'rb':
                    return BoundedLog(host.daemon_log)
                return real_open(path, mode, *args, **kwargs)
            with patches, patch.object(Path, 'open', open_log), \
                 patch('sys.stderr', new_callable=io.StringIO) as stderr:
                def run(command, **kwargs):
                    if command[:3] == ['sudo', 'rm', '-rf']:
                        self.assertIn('actual daemon failure', stderr.getvalue())
                    return host.run(command, **kwargs)
                with patch.object(runtime.subprocess, 'run', side_effect=run):
                    fixture = runtime.DisposableRuntime(Path(directory), 'docker', {}, startup_diagnostics=True)
                    with self.assertRaisesRegex(ValueError, 'exit 1'):
                        fixture.__enter__()
                self.assertEqual(reads, [8192])
                self.assertIn('docker startup diagnostics:', stderr.getvalue())
                self.assertIn('exit 1', stderr.getvalue())
                self.assertNotIn('old-prefix-must-be-omitted', stderr.getvalue())
                self.assertTrue(stderr.getvalue().endswith(host.daemon_log[-8192:].decode('utf-8', errors='replace') + '\n'))

    def test_diagnostic_read_failure_preserves_original_exception_and_cleanup(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            primary = ValueError('original startup failure')
            real_open = Path.open
            def fail_read(path, mode='r', *args, **kwargs):
                if path.name == 'service.log' and mode == 'rb':
                    raise OSError('cannot read daemon log')
                return real_open(path, mode, *args, **kwargs)
            with patches, patch.object(Path, 'open', fail_read), \
                 patch.object(runtime.DisposableRuntime, '_start', side_effect=primary), \
                 patch('sys.stderr', new_callable=io.StringIO):
                fixture = runtime.DisposableRuntime(Path(directory), 'docker', {}, startup_diagnostics=True)
                with self.assertRaises(ValueError) as raised:
                    fixture.__enter__()
                self.assertIs(raised.exception, primary)
                self.assertIn('Startup diagnostics unavailable: OSError', primary.__notes__)
                self.assertTrue(any(c[:3] == ['sudo', 'rm', '-rf'] for c in host.calls))

    def test_first_info_timeout_is_retried_within_readiness_budget(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            host.info_timeouts = 1
            with patches, patch.object(runtime.time, 'monotonic', side_effect=lambda: host.clock), \
                 patch.object(runtime.time, 'sleep', side_effect=lambda seconds: setattr(host, 'clock', host.clock + seconds)):
                with runtime.DisposableRuntime(Path(directory), 'docker', {}):
                    self.assertEqual(host.probe_timeouts, [5, 5])
                    self.assertLess(host.clock, 45)
                self.assertFalse(host.firewall)

    def test_readiness_exhaustion_preserves_primary_error_when_stop_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            host.info_never_ready = True
            host.fail = 'stop'
            with patches, patch.object(runtime.time, 'monotonic', side_effect=lambda: host.clock), \
                 patch.object(runtime.time, 'sleep', side_effect=lambda seconds: setattr(host, 'clock', host.clock + seconds)):
                fixture = runtime.DisposableRuntime(Path(directory), 'docker', {})
                with self.assertRaisesRegex(ValueError, 'did not become ready') as raised:
                    fixture.__enter__()
                self.assertEqual(host.clock, 45)
                self.assertGreater(host.probe_timeouts[-1], 0)
                self.assertLess(host.probe_timeouts[-1], 5)
                self.assertTrue(all(0 < timeout <= 5 for timeout in host.probe_timeouts))
                self.assertTrue(any('cleanup failed' in note for note in raised.exception.__notes__))
                self.assertTrue(host.firewall)
                self.assertIn(fixture.bridge, host.bridges)
                self.assertFalse(any(c[:3] == ['sudo', 'rm', '-rf'] for c in host.calls))
                host.fail = None
                fixture.__exit__(None, None, None)

    def test_stop_uses_verified_daemon_pidfile_before_api_is_ready(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            host.separate_launcher = True
            with patches:
                with runtime.DisposableRuntime(Path(directory), 'docker', {}) as fixture:
                    path = fixture.root / 'service.json'
                    spec = json.loads(path.read_text())
                    daemon_pid = int((fixture.root / 'service.pid').read_text())
                    spec['pid'] = daemon_pid + 1000
                    path.write_text(json.dumps(spec))
                    (fixture.root / 'api.sock').unlink()
                    runtime.control(path, 'stop')
                    self.assertIn(['sudo', 'kill', '-TERM', str(daemon_pid)], host.calls)
                    self.assertNotIn(['sudo', 'kill', '-TERM', str(spec['pid'])], host.calls)
                    self.assertFalse(host.firewall)

    def test_pidfile_does_not_authorize_killing_an_unrelated_process(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            with patches:
                with runtime.DisposableRuntime(Path(directory), 'docker', {}) as fixture:
                    pidfile = fixture.root / 'service.pid'
                    daemon_pid = pidfile.read_text()
                    foreign_pid = '9999'
                    cmdline = host.path('/proc/' + foreign_pid + '/cmdline')
                    cmdline.parent.mkdir(parents=True)
                    cmdline.write_bytes(b'unrelated-daemon\0')
                    pidfile.write_text(foreign_pid)
                    with self.assertRaisesRegex(ValueError, 'no longer belongs'):
                        runtime.control(fixture.root / 'service.json', 'stop')
                    self.assertNotIn(['sudo', 'kill', '-TERM', foreign_pid], host.calls)
                    pidfile.write_text(daemon_pid)

    def test_owned_bridge_survives_stop_restart_and_is_deleted_after_shutdown(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            with patches:
                fixture = runtime.DisposableRuntime(Path(directory), 'docker', {})
                with fixture:
                    spec = fixture.root / 'service.json'
                    command = json.loads(spec.read_text())['command']
                    self.assertNotIn('--bip', command)
                    self.assertEqual(command[command.index('--bridge') + 1], fixture.bridge)
                    marker = fixture.root / 'persisted-data'
                    marker.write_text('owned storage')
                    runtime.control(spec, 'stop')
                    self.assertIn(fixture.bridge, host.bridges)
                    self.assertFalse(host.firewall)
                    runtime.control(spec, 'start')
                    self.assertEqual(marker.read_text(), 'owned storage')
                    self.assertEqual(len(host.firewall), 1)
                self.assertFalse(host.bridges)
                self.assertFalse(host.firewall)
                self.assertEqual(sum(c[:4] == ['sudo', 'ip', 'link', 'add'] for c in host.calls), 1)
                self.assertEqual(sum(c[:4] == ['sudo', 'ip', 'link', 'delete'] for c in host.calls), 1)

    def test_failed_creation_preserves_existing_bridge(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            with patches:
                fixture = runtime.DisposableRuntime(Path(directory), 'docker', {})
                host.bridges[fixture.bridge] = {'address': 'unrelated', 'up': True}
                with self.assertRaises(subprocess.CalledProcessError):
                    fixture.__enter__()
                self.assertEqual(host.bridges[fixture.bridge], {'address': 'unrelated', 'up': True})
                self.assertFalse(any(c[:4] == ['sudo', 'ip', 'link', 'delete'] for c in host.calls))
                self.assertFalse(host.processes)

    def test_partial_setup_releases_only_owned_bridge(self):
        for failure in ['address', 'up', 'start']:
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as directory:
                host, patches = self.fake_host(directory)
                host.fail = failure
                host.bridges['unrelated'] = {'address': 'unrelated', 'up': True}
                with patches:
                    fixture = runtime.DisposableRuntime(Path(directory), 'docker', {})
                    with self.assertRaises((subprocess.CalledProcessError, ValueError)):
                        fixture.__enter__()
                    self.assertEqual(set(host.bridges), {'unrelated'})
                    self.assertFalse(host.firewall)

    def test_cleanup_failure_preserves_primary_error_and_live_resources(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            with patches:
                fixture = runtime.DisposableRuntime(Path(directory), 'docker', {})
                primary = ValueError('body failed')
                with self.assertRaises(ValueError) as raised:
                    with fixture:
                        host.fail = 'stop'
                        raise primary
                self.assertIs(raised.exception, primary)
                self.assertIn('cleanup failed', primary.__notes__[0])
                self.assertIn(fixture.bridge, host.bridges)
                self.assertTrue(host.firewall)
                self.assertFalse(any(c[:3] == ['sudo', 'rm', '-rf'] for c in host.calls))
                host.fail = None
                fixture.__exit__(None, None, None)

    def test_partial_setup_cleanup_failure_preserves_setup_error(self):
        with tempfile.TemporaryDirectory() as directory:
            host, patches = self.fake_host(directory)
            primary = ValueError('address setup failed')
            def run(command, **kwargs):
                if command[:4] == ['sudo', 'ip', 'address', 'add']:
                    raise primary
                if command[:4] == ['sudo', 'ip', 'link', 'delete']:
                    raise ValueError('bridge cleanup failed')
                return host.run(command, **kwargs)
            with patches, patch.object(runtime.subprocess, 'run', side_effect=run):
                fixture = runtime.DisposableRuntime(Path(directory), 'docker', {})
                with self.assertRaises(ValueError) as raised:
                    fixture.__enter__()
                self.assertIs(raised.exception, primary)
                self.assertIn('bridge cleanup failed', primary.__notes__[0])
                self.assertTrue(fixture.bridge_owned)
                self.assertFalse(host.processes)

    def test_cli_checks_only_info_and_lifecycle_for_each_runtime(self):
        calls = []
        class Fixture:
            def __init__(self, state, name, environment, startup_diagnostics=False):
                if not startup_diagnostics:
                    raise AssertionError('CLI must opt in to startup diagnostics')
                self.root = state / name
                self.environment = {'PRIVATE_RUNTIME': name}
                self.name = name
            def __enter__(self):
                calls.append((self.name, 'start'))
                return self
            def __exit__(self, *args):
                calls.append((self.name, 'stop'))
        with tempfile.TemporaryDirectory() as directory, \
             patch.dict(os.environ, {'TMPDIR': directory, 'RUNNER_TEMP': '/unused-runner-temp'}), \
             patch.object(runtime, 'DisposableRuntime', Fixture), \
             patch.object(runtime, 'control', side_effect=lambda p, a: calls.append((p.parent.name, a))), \
             patch.object(runtime.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0)) as run, \
             patch('sys.stdout', new_callable=io.StringIO) as output:
            runtime.main(['--check', 'docker', 'podman'])
            self.assertEqual(calls, [(name, action) for name in ['docker', 'podman'] for action in ['start', 'stop', 'start', 'stop']])
            self.assertEqual([c.args[0] for c in run.call_args_list], [['docker', 'info']] * 2 + [['podman', 'info']] * 2)
            self.assertEqual(output.getvalue().count('start/info/stop/restart/info/stop OK'), 2)
            self.assertFalse(list(Path(directory).iterdir()))

    def test_cli_failed_restart_reports_tail_before_cleanup_and_preserves_failure(self):
        for diagnostics_fail in [False, True]:
            with self.subTest(diagnostics_fail=diagnostics_fail), tempfile.TemporaryDirectory() as directory:
                host, patches = self.fake_host(directory)
                failures = []
                deleted = []
                def popen(command, **kwargs):
                    if host.processes:
                        host.fail = 'start'
                        host.daemon_log = b'old-restart-prefix' + b'x' * 8192 + b'\nfailed restart daemon tail\n'
                    return host.popen(command, **kwargs)
                real_diagnostics = runtime.DisposableRuntime._print_startup_diagnostics
                def diagnostics(fixture, error):
                    failures.append(error)
                    if diagnostics_fail:
                        raise OSError('diagnostic output failed')
                    real_diagnostics(fixture, error)
                with patches, patch.dict(os.environ, {'TMPDIR': directory}), \
                     patch.object(runtime.subprocess, 'Popen', side_effect=popen), \
                     patch.object(runtime.DisposableRuntime, '_print_startup_diagnostics', diagnostics), \
                     patch('sys.stderr', new_callable=io.StringIO) as stderr:
                    def run(command, **kwargs):
                        result = host.run(command, **kwargs)
                        if command[:3] == ['sudo', 'rm', '-rf']:
                            if not diagnostics_fail:
                                self.assertIn('failed restart daemon tail', stderr.getvalue())
                                self.assertNotIn('old-restart-prefix', stderr.getvalue())
                            deleted.append(command[-1])
                            shutil.rmtree(command[-1])
                        return result
                    with patch.object(runtime.subprocess, 'run', side_effect=run):
                        with self.assertRaisesRegex(ValueError, 'failed to start.*exit 1') as raised:
                            runtime.main(['--check', 'docker'])
                    self.assertEqual(len(host.processes), 2)
                    self.assertTrue(all(not p['running'] for p in host.processes.values()))
                    self.assertEqual(len(deleted), 1)
                    self.assertFalse(Path(deleted[0]).exists())
                    self.assertEqual(len(failures), 1)
                    self.assertIs(raised.exception, failures[0])
                    if diagnostics_fail:
                        self.assertIn('Startup diagnostics unavailable: OSError', raised.exception.__notes__)

    def test_cli_owned_paths_fit_docker_libnetwork_unix_socket_limit(self):
        real_fixture = runtime.DisposableRuntime
        sockets = []
        class Fixture:
            def __init__(self, state, name, environment, startup_diagnostics=False):
                # Use actual tempfile-generated state and runtime basenames,
                # projected under the GitHub Ubuntu runner's temporary path.
                fixture = real_fixture(state, name, environment, startup_diagnostics=startup_diagnostics)
                self.root = fixture.root
                self.environment = fixture.environment
                sockets.append(Path('/home/runner/work/_temp') / state.name / self.root.name / 'exec/libnetwork/0123456789ab.sock')
            def __enter__(self):
                return self
            def __exit__(self, *args):
                self.root.rmdir()
        with tempfile.TemporaryDirectory() as directory, \
             patch.dict(os.environ, {'TMPDIR': directory}), \
             patch.object(runtime, 'DisposableRuntime', Fixture), \
             patch.object(runtime, 'control'), \
             patch.object(runtime.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0)), \
             patch('sys.stdout', new_callable=io.StringIO):
            runtime.main(['--check', 'docker'])
        self.assertEqual(len(sockets), 1)
        # Linux sockaddr_un.sun_path has 108 bytes including the trailing NUL.
        self.assertLessEqual(len(os.fsencode(sockets[0])), 107)

    def test_cli_preserves_state_if_fixture_shutdown_fails(self):
        roots = []
        class Fixture:
            def __init__(self, state, name, environment, startup_diagnostics=False):
                self.root = state / name
                self.root.mkdir()
                self.environment = {}
                roots.append(self.root)
            def __enter__(self):
                return self
            def __exit__(self, *args):
                raise ValueError('owned runtime did not stop')
        with tempfile.TemporaryDirectory() as directory, \
             patch.dict(os.environ, {'RUNNER_TEMP': directory}), \
             patch.object(runtime, 'DisposableRuntime', Fixture), \
             patch.object(runtime, 'control'), \
             patch.object(runtime.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0)):
            with patch.dict(os.environ):
                os.environ.pop('TMPDIR', None)
                with self.assertRaisesRegex(ValueError, 'owned runtime did not stop'):
                    runtime.main(['--check', 'docker'])
            self.assertEqual(roots[0].parent.parent, Path(directory))
            self.assertTrue(roots[0].is_dir())


class ReleaseCleanupTests(unittest.TestCase):
    def test_retained_runtime_prevents_outer_state_deletion(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'release-provider-e2e'
            retained = state / 'runtime-docker-owned'
            retained.mkdir(parents=True)
            (retained / 'service.json').write_text('{}')
            (state / 'owner.json').write_text(json.dumps({'run': 'owned'}))
            with patch.dict(os.environ, {'RUNNER_TEMP': directory}), \
                 patch.object(e2e, 'authorize', return_value={'run': 'owned'}), \
                 patch.object(e2e.subprocess, 'run') as run:
                with self.assertRaisesRegex(ValueError, 'shutdown was not confirmed'):
                    e2e.cleanup(state)
                run.assert_not_called()
                self.assertTrue((retained / 'service.json').exists())

    def test_ordinary_owned_state_can_be_deleted_after_runtime_cleanup(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / 'release-provider-e2e'
            state.mkdir()
            (state / 'owner.json').write_text(json.dumps({'run': 'owned'}))
            with patch.dict(os.environ, {'RUNNER_TEMP': directory}), \
                 patch.object(e2e, 'authorize', return_value={'run': 'owned'}), \
                 patch.object(e2e.subprocess, 'run') as run:
                e2e.cleanup(state)
                run.assert_called_once_with(['sudo', 'rm', '-rf', '--', str(state)], check=True)


class CertificationTests(unittest.TestCase):
    def setUp(self):
        self.policy = json.loads((e2e.ROOT / 'release/policy.json').read_text())
        self.commit, self.fingerprint = 'a'*40, 'b'*64
        self.env = {'GITHUB_RUN_ID': '100', 'GITHUB_RUN_ATTEMPT': '2'}
        self.report = {'candidate': self.commit, 'source_fingerprint': self.fingerprint, 'reviewed': False,
                       'origin': {'repository': e2e.REPO, 'workflow': '.github/workflows/release.yml', 'ref': 'refs/tags/v' + self.policy['version'], 'run_id': '100', 'run_attempt': '1'},
                       'records': [], 'runtime_recovery': [], 'images': {'amd64': 'sha256:'+'1'*64, 'arm64': 'sha256:'+'2'*64}}
        for row in self.policy['required_evidence']:
            if row['scenario'] == 'disposable-github-publication':
                continue
            scenario = json.loads((e2e.ROOT / 'conformance/scenarios' / (row['scenario']+'.json')).read_text())
            provider = row['provider']
            versions = {provider: 'claude-agent-sdk@0.3.332' if provider == 'claude-sdk' else 'codex-cli 0.172.0' if provider.startswith('codex') else '2.1.323 (Claude Code)'}
            if row['scenario'].startswith('mixed-development-'):
                versions['codex-app-server'] = 'codex_cli_rs/0.172.0 (Linux 6.11.0; x86_64)'
            record = dict(row, engine={'commit': self.commit, 'source_fingerprint': self.fingerprint, 'version': self.policy['version'], 'dirty': 'false'},
                          assertions={a: True for a in scenario['assertions']}, provider_versions=versions,
                          invocations=[{'id': 'invocation-'+p, 'provider': p, 'version': v} for p,v in versions.items()],
                          configuration_fingerprint='c'*64, started='2026-11-13T00:00:00Z', finished='2026-11-13T00:01:00Z')
            if row.get('runtime'):
                record.update(image_digest=self.report['images']['amd64'], runtime_version='1.0.0')
            self.report['records'].append(record)
        for row in self.policy['required_runtime_recovery']:
            self.report['runtime_recovery'].append(dict(row, candidate=self.commit, source_fingerprint=self.fingerprint,
                                                      image_digest=self.report['images']['amd64'], runtime_version='1.0.0', assertions={a: True for a in e2e.RECOVERY}))
        self.kwargs = dict(policy=self.policy, commit=self.commit, fingerprint=self.fingerprint, environment=self.env)

    def validate(self, report=None):
        return cert.validate_automated(report or self.report, **self.kwargs)

    def test_complete_coverage_and_certification_retry_reuses_original_attempt(self):
        self.validate()
        signed = copy.deepcopy(self.report)
        signed['reviewed'] = True
        signed['records'].append({'scenario': 'disposable-github-publication'})
        cert.match_signed(signed, self.report, **self.kwargs)
        self.env['GITHUB_RUN_ATTEMPT'] = '3'
        cert.match_signed(signed, self.report, **self.kwargs)

    def test_reject_foreign_candidate_run_future_attempt_and_changed_image(self):
        mutations = [lambda r: r.update(candidate='f'*40), lambda r: r.update(source_fingerprint='f'*64),
                     lambda r: r['origin'].update(run_id='99'), lambda r: r['origin'].update(run_attempt='3'),
                     lambda r: r['origin'].update(workflow='test.yml'), lambda r: r['images'].update(amd64='sha256:'+'3'*64),
                     lambda r: r['records'].pop(), lambda r: r['runtime_recovery'].pop(),
                     lambda r: r['records'][0].update(error='failed'), lambda r: r['records'][0].update(invocations=[]),
                     lambda r: r['records'][0]['assertions'].update(usage_observed=False)]
        for mutate in mutations:
            value=copy.deepcopy(self.report)
            mutate(value)
            with self.subTest(mutate=mutate), self.assertRaises(ValueError):
                self.validate(value)

    def test_pr_evidence_cannot_be_certified_even_with_a_tag_shaped_ref(self):
        for ref in ['refs/pull/42/merge', 'refs/tags/v' + self.policy['version']]:
            report = copy.deepcopy(self.report)
            report['origin'].update(kind='pull_request', ref=ref)
            cert.validate_coverage(report, self.policy, self.commit, self.fingerprint)
            with self.assertRaises(ValueError):
                cert.validate_automated(report, self.policy, self.commit, self.fingerprint, self.env)

    def test_signed_report_cannot_change_automated_records_or_origin(self):
        for key in ['origin', 'records', 'runtime_recovery', 'images', 'candidate', 'source_fingerprint', 'reviewed']:
            signed=copy.deepcopy(self.report)
            signed['reviewed']=True
            signed[key]=False
            with self.subTest(key=key), self.assertRaises((ValueError, TypeError)):
                cert.match_signed(signed, self.report, **self.kwargs)

    def test_sanitization_removes_private_transcripts_paths_and_rejects_secret_fields(self):
        record=copy.deepcopy(self.report['records'][0])
        record.update(artifacts=['/private/state'], stdout='SECRET transcript', configuration={'token':'SECRET'})
        cleaned=e2e.sanitized(record, ['SECRET'])
        self.assertNotIn('artifacts',cleaned)
        self.assertNotIn('SECRET',json.dumps(cleaned))
        record['provider_versions']['codex-cli']='SECRET'
        with self.assertRaises(ValueError):
            e2e.sanitized(record,['SECRET'])
        record = next(r for r in self.report['records'] if r['provider'] == 'claude-cli')
        self.assertEqual(e2e.sanitized(record, [])['provider_versions']['claude-cli'], '2.1.323 (Claude Code)')

    def test_sanitization_rejects_absent_or_malformed_invocation_identity(self):
        for invocations in [None, [], {}, [None], [{}], [{'id': 'original', 'provider': 'claude-sdk', 'version': ''}]]:
            record = copy.deepcopy(self.report['records'][0])
            record['invocations'] = invocations
            with self.subTest(invocations=invocations), self.assertRaisesRegex(ValueError, 'observed provider identity'):
                e2e.sanitized(record, [])
        record = copy.deepcopy(self.report['records'][0])
        del record['invocations']
        with self.assertRaisesRegex(ValueError, 'observed provider identity'):
            e2e.sanitized(record, [])

class SetupTests(unittest.TestCase):
    def test_private_write_is_exclusive_and_private_with_permissive_umask(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'credential'
            previous = os.umask(0)
            try:
                e2e.private_write(path, 'private-token')
            finally:
                os.umask(previous)
            self.assertEqual(path.read_text(), 'private-token')
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            with self.assertRaises(FileExistsError):
                e2e.private_write(path, 'replacement')
            self.assertEqual(path.read_text(), 'private-token')
            link = Path(directory) / 'credential-link'
            link.symlink_to(path)
            with self.assertRaises(FileExistsError):
                e2e.private_write(link, 'replacement')
            self.assertEqual(path.read_text(), 'private-token')

    def test_setup_materializes_owned_state_from_matching_fake_archive(self):
        version = json.loads((e2e.ROOT / 'release/policy.json').read_text())['version']
        commit, fingerprint = 'a' * 40, 'b' * 64
        origin = {'GITHUB_ACTIONS': 'true', 'GITHUB_REPOSITORY': e2e.REPO,
                  'GITHUB_EVENT_NAME': 'push', 'GITHUB_REF': 'refs/tags/v' + version,
                  'GITHUB_WORKFLOW_REF': e2e.REPO + '/.github/workflows/release.yml@refs/tags/v' + version,
                  'GITHUB_RUN_ID': '100', 'GITHUB_RUN_ATTEMPT': '1', 'GITHUB_SHA': commit}
        codex = {'tokens': {'access_token': 'fake-access-token', 'account_id': 'fake-account'}}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            state, dist = root / 'release-provider-e2e', root / 'dist'
            dist.mkdir()
            package_name = 'agent-workflow-' + version + '-linux-amd64'
            data = json.dumps({'commit': commit, 'dirty': 'false', 'source_fingerprint': fingerprint}).encode()
            with tarfile.open(dist / (package_name + '.tar.gz'), 'w:gz') as bundle:
                member = tarfile.TarInfo(package_name + '/build.json')
                member.size = len(data)
                bundle.addfile(member, io.BytesIO(data))
            with patch.dict(os.environ, dict(origin, CODEX_AUTH_JSON=json.dumps(codex), CLAUDE_CODE_OAUTH_TOKEN='fake-claude-token'), clear=True), \
                 patch.object(e2e, 'git', return_value=commit), patch.object(e2e, 'source_fingerprint', return_value=fingerprint), \
                 patch.object(e2e, 'mask'), patch.object(e2e.subprocess, 'run') as run:
                e2e.setup(state, dist)
                expected_origin = e2e.authorize()
                with self.assertRaises(FileExistsError):
                    e2e.setup(state, dist)
            self.assertEqual(json.loads((state / 'codex/auth.json').read_text()), codex)
            self.assertEqual((state / 'claude-token').read_text(), 'fake-claude-token')
            self.assertEqual((state / 'package').read_text(), str(state / package_name))
            for name in ['owner.json', 'origin.json']:
                self.assertEqual(json.loads((state / name).read_text()), expected_origin)
            for name in ['owner.json', 'origin.json', 'package', 'codex/auth.json', 'codex/config.toml', 'claude-token']:
                self.assertEqual((state / name).stat().st_mode & 0o777, 0o600, name)
            for name in ['', 'codex', 'claude', 'home']:
                self.assertEqual((state / name).stat().st_mode & 0o777, 0o700, name)
            run.assert_called_once_with(['npm', 'ci', '--prefix', str(state / package_name / 'bridge/claude'),
                                         '--ignore-scripts', '--no-audit', '--no-fund'], check=True)

    def test_missing_invalid_expired_and_api_credentials_fail_without_login(self):
        import base64
        encode=lambda x: base64.urlsafe_b64encode(json.dumps(x).encode()).decode().rstrip('=')
        jwt='header.'+encode({'exp':time.time()-1})+'.signature'
        cases=[('', ''), ('{}','token'), ('not JSON','token'), (json.dumps({'tokens':{'access_token':jwt,'account_id':'account'}}),'token'),
               (json.dumps({'OPENAI_API_KEY':'api-key','tokens':{'access_token':'opaque','account_id':'account'}}),'token')]
        for codex,claude in cases:
            with self.subTest(codex=codex),self.assertRaises(ValueError):
                e2e.credentials(codex,claude)
        self.assertEqual(e2e.credentials('{"tokens":{"access_token":"opaque","account_id":"account"}}','token')[1], 'token')

    def test_every_required_scenario_has_setup_and_phase(self):
        policy=json.loads((e2e.ROOT/'release/policy.json').read_text())
        rows=e2e.rows(policy,'smoke')+e2e.rows(policy,'matrix')
        self.assertEqual(len(rows),16)
        self.assertEqual(len(e2e.rows(policy,'smoke')),7)
        self.assertFalse(any(r['scenario']=='disposable-github-publication' for r in rows))
        for row in rows:
            cfg=e2e.configuration(Path('/private'),Path('/package'),row.get('runtime'),'sha256:'+'1'*64)
            agent=next(a for a in cfg['agents'].values() if a['provider']==row['provider'])
            self.assertEqual(agent['authentication']['mode'],'native')
            if row.get('runtime'):
                self.assertEqual(agent['execution']['image'],'sha256:'+'1'*64)
                self.assertEqual(agent['execution']['runtime'],row['runtime'])
        pins=json.loads((e2e.ROOT/'images/pins.json').read_text())
        lock=json.loads((e2e.ROOT/'conformance/providers/package-lock.json').read_text())
        self.assertEqual(lock['packages']['node_modules/@anthropic-ai/claude-code']['version'],pins['claude_cli'])

    def test_private_credentials_not_forwarded_to_controller_environment(self):
        with tempfile.TemporaryDirectory() as d:
            state=Path(d)
            (state/'claude-token').write_text('claude-token')
            with patch.dict(os.environ,GH_TOKEN='github-token',CODEX_AUTH_JSON='codex-json',OPENAI_API_KEY='api-token'):
                env=e2e.provider_env(state)
            self.assertFalse({'GH_TOKEN','CODEX_AUTH_JSON','OPENAI_API_KEY'} & set(env))
            self.assertEqual(env['CLAUDE_CODE_OAUTH_TOKEN'],'claude-token')

    def test_environment_setup_preserves_existing_reviewers_and_requires_explicit_replacement(self):
        current={'can_admins_bypass':False,'deployment_branch_policy':{'custom_branch_policies':True},
                 'protection_rules':[{'type':'wait_timer','wait_timer':5},{'type':'required_reviewers','prevent_self_review':True,
                  'reviewers':[{'type':'Team','reviewer':{'id':7}}]}]}
        calls=[]
        def api(method,path,data=None,**kwargs):
            calls.append((method,path,data))
            if method=='GET' and path.endswith('release-certification'):
                return current
            if method=='GET':
                return {'branch_policies':[{'name':'v*','type':'tag'}]}
            return {}
        with patch.object(environments,'api',side_effect=api):
            environments.configure('release-certification',123)
        body=next(data for method,path,data in calls if method=='PUT')
        self.assertEqual(body['wait_timer'],5)
        self.assertEqual(body['reviewers'],[{'type':'Team','id':7},{'type':'User','id':123}])
        self.assertFalse(body['prevent_self_review'])
        self.assertFalse(any(method=='POST' for method,path,data in calls))

    def test_secret_upload_uses_stdin_and_suppresses_service_diagnostics(self):
        with tempfile.TemporaryDirectory() as d:
            path=Path(d)/'credential'
            path.write_bytes(b'private-token')
            with patch.object(environments.subprocess,'run',return_value=subprocess.CompletedProcess([],0)) as run:
                environments.upload('CLAUDE_CODE_OAUTH_TOKEN',path)
                args,kwargs=run.call_args
                self.assertNotIn('private-token',repr(args))
                self.assertEqual(kwargs['input'],b'private-token')
                self.assertTrue(kwargs['capture_output'])

    def test_disposable_runtime_targets_only_private_daemons_and_storage(self):
        for name in ['docker','podman']:
            with self.subTest(runtime=name),tempfile.TemporaryDirectory() as d:
                commands=[]
                with patch.object(runtime,'control',side_effect=lambda p,a: commands.append((json.loads(p.read_text()),a))), \
                     patch.object(runtime.shutil,'which',side_effect=lambda x:'/usr/bin/'+x), \
                     patch.object(runtime.subprocess,'run'),patch.object(runtime.os,'getuid',return_value=1001):
                    with runtime.DisposableRuntime(Path(d),name,{'PATH':'/usr/bin'}) as fixture:
                        if fixture.runroot is not None:
                            self.addCleanup(shutil.rmtree, fixture.runroot, True)
                        spec=json.loads((fixture.root/'service.json').read_text())
                        command=spec['command']
                        for option in (['--data-root','--exec-root','--pidfile','--host'] if name=='docker' else ['--root','--tmpdir','--network-config-dir']):
                            self.assertIn(str(fixture.root),command[command.index(option)+1])
                        if name=='podman':
                            self.assertEqual(command[command.index('--runroot')+1], str(fixture.runroot))
                            self.assertLessEqual(len(os.fsencode(fixture.runroot)), 50)
                        self.assertNotIn('build',command)
                        self.assertNotIn('login',command)
                    self.assertEqual([a for s,a in commands],['start','stop'])

class ReleasePhaseTests(unittest.TestCase):
    def test_candidate_does_not_read_conformance_and_never_authorizes_publication(self):
        import contextlib
        import io
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory)
            (root/'release/keys').mkdir(parents=True)
            (root/'internal/buildinfo').mkdir(parents=True)
            (root/'release/policy.json').write_text(json.dumps({'version':'0.2.0','signers':['fixture']}))
            (root/'internal/buildinfo/info.go').write_text('const Version = "0.2.0"')
            def git(*args):
                if args[0]=='status': return ''
                if args[0]=='cat-file': return 'tag' if args[1]=='-t' else 'tag v0.2.0\ntype commit\n\nfixture'
                if args[0]=='rev-parse': return 'a'*40
                self.fail(args)
            output=io.StringIO()
            with patch.object(gate,'ROOT',root),patch.object(gate,'git',side_effect=git), \
                 patch.object(gate,'source_fingerprint',return_value='b'*64),patch.object(gate,'trusted_signature',return_value='fixture') as signatures, \
                 patch.object(gate,'validate_evidence',side_effect=AssertionError('candidate read evidence')), \
                 patch.object(gate,'validate_remote') as remote,patch.object(gate.subprocess,'run'), \
                 patch('sys.argv',['validate-release.py','v0.2.0','--phase','candidate']),contextlib.redirect_stdout(output):
                gate.main()
                self.assertEqual(signatures.call_count,1)
                remote.assert_called_once()
            self.assertFalse(json.loads(output.getvalue())['publication_authorized'])

    def test_publisher_refuses_another_workflow_before_external_effects(self):
        publisher=module('publish-release')
        with patch.dict(os.environ,GITHUB_WORKFLOW_REF='dk-code-factory/agent-workflow/.github/workflows/other.yml@refs/tags/v0.2.0'), \
             patch.object(publisher,'run',side_effect=AssertionError('unexpected subprocess')):
            with self.assertRaises(ValueError):
                publisher.validate_certified(Path('/unused'),'v0.2.0')
