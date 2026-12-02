"""Owned, disposable runtime services and provider-free startup checks."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time


def service_environment(spec):
    return dict(spec['environment'])


def control(path, action):
    spec = json.loads(path.read_text())
    root = path.parent
    env = service_environment(spec)
    if action == 'stop':
        pid = spec.get('pid')
        # sudo may still be the recorded launcher when startup fails before
        # the API is ready. The private pidfile identifies dockerd itself;
        # its command line must still pass the ownership check below.
        if spec['runtime'] == 'docker' and (root / 'service.pid').exists():
            pid = int((root / 'service.pid').read_text())
        if pid:
            cmdline = Path('/proc/' + str(pid) + '/cmdline')
            if cmdline.exists():
                if str(root).encode() not in cmdline.read_bytes():
                    raise ValueError('runtime PID no longer belongs to this fixture')
                subprocess.run((['sudo'] if spec['runtime'] == 'docker' else []) + ['kill', '-TERM', str(pid)], check=True, capture_output=True)
                deadline = time.monotonic() + 30
                while cmdline.exists() and cmdline.read_bytes() and time.monotonic() < deadline:
                    time.sleep(.1)
                if cmdline.exists() and cmdline.read_bytes():
                    raise ValueError('owned runtime did not stop')
        return
    if action != 'start':
        raise ValueError('unknown runtime action')
    with (root / 'service.log').open('ab') as log:
        process = subprocess.Popen(spec['command'], env={k:v for k,v in env.items() if k not in ['CONTAINER_HOST','DOCKER_HOST']}, stdout=log, stderr=log, start_new_session=True)
    spec['pid'] = process.pid
    path.write_text(json.dumps(spec))
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        exit_code = process.poll()
        if exit_code is not None:
            raise ValueError(spec['runtime'] + ' disposable runtime service failed to start (exit ' + str(exit_code) + ')')
        if spec['runtime'] == 'docker' and (root / 'service.pid').exists():
            spec['pid'] = int((root / 'service.pid').read_text())
            path.write_text(json.dumps(spec))
        if spec['runtime'] == 'docker' and (root / 'api.sock').exists():
            subprocess.run(['sudo', 'chown', str(os.getuid()) + ':' + str(os.getgid()), str(root / 'api.sock')], check=True, capture_output=True)
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        try:
            result = subprocess.run([spec['runtime'], 'info'], env=env, capture_output=True, timeout=min(5, remaining))
        except subprocess.TimeoutExpired:
            # A slow first probe is expected while the private daemon starts.
            # Retry only within the original readiness deadline.
            pass
        else:
            if result.returncode == 0:
                spec['pid'] = int((root / 'service.pid').read_text()) if spec['runtime'] == 'docker' else process.pid
                path.write_text(json.dumps(spec))
                return
        remaining = deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(.2, remaining))
    error = ValueError('disposable runtime service did not become ready')
    try:
        control(path, 'stop')
    except BaseException as cleanup_error:
        error.add_note('Disposable runtime cleanup failed: ' + str(cleanup_error))
    raise error


class DisposableRuntime:
    def __init__(self, state, runtime, environment, startup_diagnostics=False):
        self.environment = dict(environment)
        self.runtime = runtime
        self.root = Path(tempfile.mkdtemp(prefix='runtime-' + runtime + '-', dir=state)) if runtime else None
        self.control = None
        self.bridge = 'awe2e' + self.root.name[-6:] if runtime == 'docker' else None
        self.bridge_owned = False
        self.runroot = None
        self.startup_diagnostics = startup_diagnostics

    def __enter__(self):
        if not self.runtime:
            return self
        try:
            return self._start()
        except BaseException as error:
            if self.startup_diagnostics:
                try:
                    self._print_startup_diagnostics(error)
                except Exception as diagnostic_error:
                    error.add_note('Startup diagnostics unavailable: ' + type(diagnostic_error).__name__)
            self.__exit__(*sys.exc_info())
            raise

    def _print_startup_diagnostics(self, error):
        # Only the provider-free --check caller opts in. Ordinary release
        # fixtures must never publish raw daemon logs.
        print(self.runtime + ' startup diagnostics: ' + str(error), file=sys.stderr, flush=True)
        with (self.root / 'service.log').open('rb') as log:
            log.seek(0, os.SEEK_END)
            log.seek(max(0, log.tell() - 8192))
            tail = log.read(8192)
        print(tail.decode('utf-8', errors='replace'), file=sys.stderr, flush=True)

    def _start(self):
        root = self.root
        if self.runtime == 'docker':
            endpoint = 'unix://' + str(root / 'api.sock')
            (root / 'daemon.json').write_text('{}')
            # --bridge selects a user-managed bridge. Docker rejects combining
            # it with --bip, so create and address our bridge before startup.
            subprocess.run(['sudo', 'ip', 'link', 'add', 'name', self.bridge, 'type', 'bridge'], check=True, capture_output=True)
            self.bridge_owned = True
            subprocess.run(['sudo', 'ip', 'address', 'add', '172.29.0.1/24', 'dev', self.bridge], check=True, capture_output=True)
            subprocess.run(['sudo', 'ip', 'link', 'set', 'dev', self.bridge, 'up'], check=True, capture_output=True)
            command = ['sudo', shutil.which('dockerd'), '--config-file', str(root / 'daemon.json'), '--data-root', str(root / 'data'), '--exec-root', str(root / 'exec'),
                       '--pidfile', str(root / 'service.pid'), '--host', endpoint, '--bridge', self.bridge,
                       '--default-address-pool', 'base=172.28.0.0/16,size=24']
            selected = {'DOCKER_HOST': endpoint}
        else:
            if os.getuid() == 0:
                raise ValueError('Podman E2E requires a non-root runner')
            endpoint = 'unix://' + str(root / 'api.sock')
            # Podman limits runroot to 50 bytes. Keep persistent fixture state
            # here, but allocate its private runtime directory under a short parent.
            parent = os.environ.get('XDG_RUNTIME_DIR', '')
            if not parent or not Path(parent).is_absolute() or len(os.fsencode(parent)) > 38 or not Path(parent).is_dir():
                parent = '/tmp'
            try:
                self.runroot = Path(tempfile.mkdtemp(prefix='rp-', dir=parent))
            except OSError:
                if parent == '/tmp':
                    raise
                self.runroot = Path(tempfile.mkdtemp(prefix='rp-', dir='/tmp'))
            if len(os.fsencode(self.runroot)) > 50:
                raise ValueError('owned Podman runroot exceeds 50 bytes')
            command = [shutil.which('podman'), '--root', str(root / 'storage'), '--runroot', str(self.runroot),
                       '--storage-driver', 'vfs', '--tmpdir', str(root / 'tmp'), '--network-config-dir', str(root / 'networks'), 'system', 'service', '--time', '0', endpoint]
            selected = {'CONTAINER_HOST': endpoint, 'XDG_CONFIG_HOME': str(root / 'config'), 'XDG_DATA_HOME': str(root / 'user-data')}
        self.environment.update(selected)
        spec = root / 'service.json'
        pinned_env = {k:v for k,v in os.environ.items() if k in ['PATH','HOME','USER','LOGNAME','XDG_RUNTIME_DIR','LANG']}
        pinned_env.update(selected)
        spec.write_text(json.dumps({'runtime': self.runtime, 'command': command, 'environment': pinned_env}))
        self.control = root / 'control'
        # Paths are serialized with repr, never interpolated into shell code.
        self.control.write_text('#!' + sys.executable + '\nimport sys\nsys.path.insert(0, ' + repr(str(Path(__file__).parent)) + ')\nfrom release_runtime import control\nfrom pathlib import Path\ncontrol(Path(' + repr(str(spec)) + '), sys.argv[1])\n')
        self.control.chmod(0o700)
        control(spec, 'start')
        return self

    def __exit__(self, *args):
        if not self.root:
            return
        try:
            spec = self.root / 'service.json'
            if spec.exists():
                control(spec, 'stop')
            # Keep the bridge and storage if shutdown failed: the daemon may
            # still be using them. Only a successful create grants ownership.
            if self.bridge_owned:
                subprocess.run(['sudo', 'ip', 'link', 'delete', self.bridge], check=True, capture_output=True)
                self.bridge_owned = False
            if self.runroot is not None:
                subprocess.run(['sudo', 'rm', '-rf', '--', str(self.runroot)], check=True, capture_output=True)
                self.runroot = None
            # Each service has exclusive storage, so release it before the next row.
            subprocess.run(['sudo', 'rm', '-rf', '--', str(self.root)], check=True, capture_output=True)
        except BaseException as cleanup_error:
            if len(args) > 1 and args[1] is not None:
                args[1].add_note('Disposable runtime cleanup failed: ' + str(cleanup_error))
            else:
                raise


def main(argv=None):
    parser = argparse.ArgumentParser(description='Check disposable runtime startup without images, containers, or providers.')
    parser.add_argument('--check', nargs='+', choices=['docker', 'podman'], required=True)
    args = parser.parse_args(argv)
    # tempfile honors TMPDIR; GitHub runners also provide RUNNER_TEMP.
    parent = os.environ.get('TMPDIR') or os.environ.get('RUNNER_TEMP')
    environment = {k:v for k,v in os.environ.items() if k in ['PATH','HOME','USER','LOGNAME','XDG_RUNTIME_DIR','LANG']}
    state = Path(tempfile.mkdtemp(prefix='rc-', dir=parent))
    try:
        for name in args.check:
            with DisposableRuntime(state, name, environment, startup_diagnostics=True) as fixture:
                subprocess.run([name, 'info'], env=fixture.environment, check=True, capture_output=True, timeout=15)
                spec = fixture.root / 'service.json'
                control(spec, 'stop')
                try:
                    control(spec, 'start')
                except BaseException as error:
                    try:
                        fixture._print_startup_diagnostics(error)
                    except Exception as diagnostic_error:
                        error.add_note('Startup diagnostics unavailable: ' + type(diagnostic_error).__name__)
                    raise
                subprocess.run([name, 'info'], env=fixture.environment, check=True, capture_output=True, timeout=15)
            print(name + ': start/info/stop/restart/info/stop OK', flush=True)
    finally:
        # A failed shutdown must retain the service's files as well as its
        # bridge. Successful fixture cleanup leaves only this empty directory.
        if not any(state.iterdir()):
            state.rmdir()


if __name__ == '__main__':
    main()
