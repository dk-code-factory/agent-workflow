"""Deterministic release rejection tests; no live services or maintainer keys."""
import copy
import fnmatch
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import runpy
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

from release_lib import source_fingerprint
from test_guardian_assets import fixture_guardians

def module(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + '.py'))
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result

gate = module('validate-release')
publisher = module('publish-release')

class ReleaseAttestationWaitTests(unittest.TestCase):
    def response(self, error='', code=1):
        return subprocess.CompletedProcess([], code, stdout='', stderr=error)

    def test_missing_attestation_can_arrive_without_another_publication(self):
        missing = self.response('no attestations for tag v0.2.15 (sha1:' + 'a' * 40 + ')\n')
        empty = self.response('no attestations found for release v0.2.15 in agent-workflow\n')
        with patch.object(publisher.subprocess, 'run', side_effect=[missing, empty, self.response(code=0)]) as call, \
                patch.object(publisher.time, 'sleep') as sleep, patch.object(publisher.time, 'monotonic', return_value=1):
            publisher.verify_published_release('v0.2.15')
        self.assertEqual(sleep.call_count, 2)
        self.assertTrue(all(c.args[0] == ['gh', 'release', 'verify', 'v0.2.15', '--repo', publisher.REPO]
                            for c in call.call_args_list))

    def test_invalid_attestation_and_unrelated_failures_stop_immediately(self):
        for error in ['failed to verify attestations for tag v0.2.15: invalid signature',
                      'duplicate attestations found for release v0.2.15 in agent-workflow',
                      'HTTP 403', 'no attestations for tag v0.2.14 (sha1:' + 'a' * 40 + ')']:
            with self.subTest(error=error), patch.object(publisher.subprocess, 'run', return_value=self.response(error)) as call, \
                    patch.object(publisher.time, 'sleep') as sleep, self.assertRaises(subprocess.CalledProcessError):
                publisher.verify_published_release('v0.2.15')
            call.assert_called_once()
            sleep.assert_not_called()

    def test_missing_attestation_exhausts_deadline_and_command_is_bounded(self):
        missing = self.response('no attestations for tag v0.2.15 (sha1:' + 'a' * 40 + ')')
        with patch.object(publisher.subprocess, 'run', return_value=missing) as call, \
                patch.object(publisher.time, 'monotonic', side_effect=[0, 0, 120]), \
                patch.object(publisher.time, 'sleep') as sleep, self.assertRaises(subprocess.CalledProcessError):
            publisher.verify_published_release('v0.2.15')
        self.assertEqual(call.call_args.kwargs['timeout'], 120)
        sleep.assert_not_called()

class NetworkPluginTests(unittest.TestCase):
    root = Path(__file__).resolve().parents[1]

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix='network-plugin-')
        self.addCleanup(self.temporary.cleanup)
        self.directory = Path(self.temporary.name)
        # Only the test copy changes the fixed protected registry prefix.
        self.registry = self.directory / 'fixture registry'
        self.plugin = self.directory / "plugin space ' literal $(touch SHOULD_NOT_EXIST)"
        shutil.copytree(self.root / 'plugins/network-runtime', self.plugin)
        wrapper = self.plugin / 'hooks/pre-tool-use.sh'
        production = wrapper.read_text()
        self.assertEqual(production.count('/var/lib/agent-workflow/runtimes/'), 1)
        wrapper.write_text(production.replace('/var/lib/agent-workflow/runtimes/', str(self.registry) + '/'))
        self.input_path = self.directory / 'input'
        self.environment = {'PATH': '/nonexistent', 'PLUGIN_ROOT': str(self.plugin),
                            'FIXTURE_INPUT': str(self.input_path)}
        hooks = json.loads((self.plugin / 'hooks/hooks.json').read_text())['hooks']
        self.assertEqual(set(hooks), {'PreToolUse'})
        registration, = hooks['PreToolUse']
        self.assertEqual(registration['matcher'], '^Bash$')
        handler, = registration['hooks']
        self.assertEqual(handler['type'], 'command')
        self.assertFalse(handler.get('async', False))
        self.assertGreaterEqual(handler['timeout'], 10)
        self.command = handler['command']
        self.assertEqual(self.command, '/bin/sh "$PLUGIN_ROOT/hooks/pre-tool-use.sh"')

    def run_hook(self, payload=b'{"tool_name":"Bash","tool_input":{"command":"printf original","yield_time_ms":20}}\n', **environment):
        result = subprocess.run(['/bin/sh', '-c', self.command], input=payload, capture_output=True,
                                cwd=self.directory, env=dict(self.environment, **environment), timeout=5)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, b'')
        self.assertFalse((self.directory / 'SHOULD_NOT_EXIST').exists())
        self.assertLess(len(result.stdout), 1024 * 1024 + 1)
        return json.loads(result.stdout)

    def helper(self, body, name='selected'):
        launcher = self.registry / name / 'launcher'
        launcher.parent.mkdir(parents=True, exist_ok=True)
        launcher.write_text('#!/bin/sh\n' + body)
        launcher.chmod(0o755)

    def assert_denied(self, **environment):
        output = self.run_hook(**environment)
        self.assertEqual(output['hookSpecificOutput']['permissionDecision'], 'deny')
        self.assertNotIn('updatedInput', output['hookSpecificOutput'])

    def test_host_noop_and_native_catalog(self):
        self.assertEqual(self.run_hook(DOCKER_HOST='unix:///ordinary-host', CONTAINER_HOST='ssh://ordinary'), {})
        manifest = json.loads((self.plugin / '.codex-plugin/plugin.json').read_text())
        catalog = json.loads((self.root / '.agents/plugins/marketplace.json').read_text())
        self.assertEqual(manifest['name'], 'network-runtime')
        self.assertEqual(catalog['name'], 'agent-workflow')
        entry, = [item for item in catalog['plugins'] if item['name'] == 'network-runtime']
        self.assertEqual(entry['name'], manifest['name'])
        self.assertEqual(entry['source'], {'source': 'local', 'path': './plugins/network-runtime'})
        self.assertEqual(entry['policy']['installation'], 'AVAILABLE')
        self.assertFalse(self.input_path.exists())

    def test_partial_empty_and_unsafe_context_denies_before_helper(self):
        self.helper('/bin/cat > "$FIXTURE_INPUT"\nexit 9\n')
        for environment in [dict(AGENT_WORKFLOW_NETWORK_RUNTIME='selected'),
                            dict(AGENT_WORKFLOW_NETWORK_REFERENCE='{}'),
                            dict(AGENT_WORKFLOW_NETWORK_RUNTIME='', AGENT_WORKFLOW_NETWORK_REFERENCE=''),
                            *[dict(AGENT_WORKFLOW_NETWORK_RUNTIME=name, AGENT_WORKFLOW_NETWORK_REFERENCE='{}')
                              for name in ['../selected', '/selected', 'x/../selected', '-selected', '_selected',
                                           'x' * 25, 'é', 'selected\n', 'selected;id']]]:
            with self.subTest(environment=environment):
                self.assert_denied(**environment)
        self.assertFalse(self.input_path.exists())

    def test_missing_old_nonzero_and_unrecognized_helpers_deny(self):
        selected = dict(AGENT_WORKFLOW_NETWORK_RUNTIME='selected', AGENT_WORKFLOW_NETWORK_REFERENCE='{}')
        self.assert_denied(**selected)
        for body in ['exit 0\n', "printf '%s\\n' 'usage: old launcher'\n",
                     "printf '%s\\n' 'unsafe diagnostic' >&2\nexit 9\n",
                     "printf '%s\\n' '{malformed'\n",
                     "printf '%s\\n' 'AGENT_WORKFLOW_CODEX_HOOK_V1'\n",
                     "printf '%s\\n' 'AGENT_WORKFLOW_CODEX_HOOK_V1' '{}'\nexit 1\n"]:
            with self.subTest(body=body):
                self.helper(body)
                self.assert_denied(**selected)

    def test_matching_helper_receives_original_stdin_and_mode(self):
        expected = {'hookSpecificOutput': {'hookEventName': 'PreToolUse', 'permissionDecision': 'allow',
                                        'updatedInput': {'command': "export DOCKER_HOST='unix:///selected'; printf original", 'yield_time_ms': 20}}}
        body = '[ "$1" = __agent_workflow_codex_hook_v1 ] && [ "$#" = 1 ] || exit 3\n'
        body += '/bin/cat > "$FIXTURE_INPUT"\n'
        body += "printf '%s\\n' AGENT_WORKFLOW_CODEX_HOOK_V1 " + shlex.quote(json.dumps(expected)) + '\n'
        payload = b' { "tool_name": "Bash", "tool_input": {"command":"printf original", "yield_time_ms":20} } \n'
        for name in ['selected', 'A', 'a_0-' + 'x' * 20]:
            self.helper(body, name)
            for selectors in [{}, dict(DOCKER_HOST='unix:///stale', CONTAINER_HOST='unix:///missing')]:
                with self.subTest(name=name, selectors=selectors):
                    output = self.run_hook(payload, AGENT_WORKFLOW_NETWORK_RUNTIME=name,
                                           AGENT_WORKFLOW_NETWORK_REFERENCE='{}', **selectors)
                    self.assertEqual(output, expected)
                    self.assertEqual(self.input_path.read_bytes(), payload)

    def test_oversized_helper_output_is_bounded_denial(self):
        self.helper("printf '%s\\n' AGENT_WORKFLOW_CODEX_HOOK_V1 " + shlex.quote('x' * (1024 * 1024 + 100)) + '\n')
        self.assert_denied(AGENT_WORKFLOW_NETWORK_RUNTIME='selected', AGENT_WORKFLOW_NETWORK_REFERENCE='{}')


class PluginArchiveTests(unittest.TestCase):
    root = Path(__file__).resolve().parents[1]
    assets = {'.agents/plugins/marketplace.json': 0o644,
              '.claude-plugin/marketplace.json': 0o644,
              'plugins/network-runtime/.codex-plugin/plugin.json': 0o644,
              'plugins/network-runtime/hooks/hooks.json': 0o644,
              'plugins/network-runtime/hooks/pre-tool-use.sh': 0o755,
              'plugins/network-runtime/README.md': 0o644}

    def verify_fixture(self, directory, change=None, finalize=None):
        from plugin_package import plugin_files, build_plugin
        directory = Path(directory)
        version = json.loads((self.root / 'plugins/agent-workflow/plugin.json').read_text())['version']
        build_plugin(directory, version)
        for os_name in ['linux', 'darwin']:
            for arch in ['amd64', 'arm64']:
                files = {name: ((self.root / name).read_bytes(), mode) for name, mode in self.assets.items()}
                files.update({name: ((self.root / name).read_bytes(), mode) for name, mode in plugin_files().items()})
                for name in ['agent-workflow', 'agent-workflow-runtime', 'agent-workflow-guardian', 'workflow-conformance']:
                    files[name] = (b'fixture executable', 0o755)
                for name in ['agents.yml', 'LICENSE', 'NOTICE', 'licenses/index.json', 'bridge/claude/bridge.mjs', 'bridge/claude/isolation.mjs', 'bridge/claude/broker-stream.mjs', 'bridge/claude/native-effort.mjs', 'bridge/claude/package-lock.json']:
                    files[name] = (b'fixture', 0o644)
                with tempfile.TemporaryDirectory() as guardian_fixture:
                    fixture_guardians(Path(guardian_fixture))
                    for path in Path(guardian_fixture).iterdir():
                        files['guardians/' + path.name] = (path.read_bytes(), path.stat().st_mode & 0o777)
                files['build.json'] = (json.dumps({'version': version, 'source_fingerprint': 'a' * 64, 'commit': 'b' * 40, 'dirty': 'false', 'os': os_name, 'arch': arch}).encode(), 0o644)
                if change:
                    change(files)
                archive = directory / f'agent-workflow-{version}-{os_name}-{arch}.tar.gz'
                with tarfile.open(archive, 'w:gz') as bundle:
                    prefix = tarfile.TarInfo('fixture')
                    prefix.type = tarfile.DIRTYPE
                    bundle.addfile(prefix)
                    for name, (data, mode) in files.items():
                        entry = tarfile.TarInfo('fixture/' + name)
                        entry.size, entry.mode = len(data), mode
                        bundle.addfile(entry, io.BytesIO(data))
        (directory / 'SHA256SUMS').write_text(''.join(hashlib.sha256(p.read_bytes()).hexdigest() + '  ' + p.name + '\n'
                                                    for p in sorted(directory.iterdir()) if p.suffix in ['.gz', '.zip']))
        if finalize:
            finalize(directory, version)
        return subprocess.run(['python3', str(self.root / 'scripts/verify-release.py'), str(directory)], capture_output=True, text=True)

    def test_all_platform_assets_and_helper_modes(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.verify_fixture(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(len(json.loads(result.stdout)['verified_archives']), 4)

    def finalize_product(self, directory, version):
        reports = ['provider-cli-vulnerabilities.json', 'go-vulnerabilities.json',
                   'npm-vulnerabilities.json', 'codex-image-vulnerabilities.json']
        for name in reports:
            (directory / name).write_text('{}')
        (directory / 'vulnerability-summary.json').write_text(json.dumps({
            'all_checks_passed': True,
            'reports': [{'file': name, 'exit_code': 0} for name in reports],
        }))
        with patch.object(publisher, 'git', return_value='b' * 40), \
             patch.object(publisher, 'source_fingerprint', return_value='a' * 64):
            publisher.inventory(directory, 'v' + version)
        (directory / 'manifest-provenance.jsonl').write_text('fixture provenance')
        publisher.checksums(directory, 'v' + version)

    def test_complete_product_release_verifies_without_distributed_images(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.verify_fixture(directory, finalize=self.finalize_product)
            self.assertEqual(result.returncode, 0, result.stderr)
            manifest = json.loads((Path(directory) / 'release-manifest.json').read_text())
            self.assertNotIn('registry', manifest)
            self.assertFalse(any(name.startswith('worker-') for name in manifest['assets']))

    def test_product_verification_rejects_fixture_files_and_registry_manifests(self):
        for remnant in ['worker-linux-amd64.json', 'worker-linux-arm64.tar.gz',
                        'registry.json', 'image-index-provenance.jsonl', 'registry-key']:
            def finalize(directory, version):
                self.finalize_product(directory, version)
                if remnant == 'registry-key':
                    path = directory / 'release-manifest.json'
                    manifest = json.loads(path.read_text())
                    manifest['registry'] = {'image': 'fixture'}
                    path.write_text(json.dumps(manifest))
                    publisher.checksums(directory, 'v' + version)
                else:
                    (directory / remnant).write_text('CI-only fixture')
            with self.subTest(remnant=remnant), tempfile.TemporaryDirectory() as directory:
                result = self.verify_fixture(directory, finalize=finalize)
                self.assertNotEqual(result.returncode, 0)
                self.assertTrue('CI fixture images' in result.stderr or 'worker image registry' in result.stderr, result.stderr)

    def test_product_requires_all_four_successful_dependency_audits(self):
        for failure in ['missing', 'failed', 'duplicate']:
            def finalize(directory, version):
                self.finalize_product(directory, version)
                path = directory / 'vulnerability-summary.json'
                summary = json.loads(path.read_text())
                if failure == 'missing':
                    summary['reports'].pop()
                elif failure == 'failed':
                    summary['reports'][0]['exit_code'] = 1
                else:
                    summary['reports'][-1] = summary['reports'][0]
                path.write_text(json.dumps(summary))
                # Rebuild the inventory after changing an audited report.
                (directory / 'manifest-provenance.jsonl').unlink()
                with patch.object(publisher, 'git', return_value='b' * 40), \
                     patch.object(publisher, 'source_fingerprint', return_value='a' * 64):
                    publisher.inventory(directory, 'v' + version)
                (directory / 'manifest-provenance.jsonl').write_text('fixture provenance')
                publisher.checksums(directory, 'v' + version)
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as directory:
                result = self.verify_fixture(directory, finalize=finalize)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('vulnerability audits did not pass', result.stderr)

    def test_reject_missing_changed_extra_and_nonexecutable_assets(self):
        hook = 'plugins/network-runtime/hooks/pre-tool-use.sh'
        changes = [lambda files: files.pop(hook),
                   lambda files: files.__setitem__(hook, (b'changed', 0o755)),
                   lambda files: files.__setitem__(hook, (files[hook][0], 0o644)),
                   lambda files: files.__setitem__('plugins/network-runtime/unexpected', (b'extra', 0o644)),
                   lambda files: files.__setitem__('agent-workflow-runtime', (b'fixture', 0o644)),
                   lambda files: files.pop('agent-workflow-runtime'),
                   lambda files: files.__setitem__('agent-workflow', (b'', 0o755))]
        for change in changes:
            with self.subTest(change=change), tempfile.TemporaryDirectory() as directory:
                result = self.verify_fixture(directory, change)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('archive ', result.stderr)

    def test_conversion_skill_is_required_unchanged_in_each_engine_distribution(self):
        skill = 'plugins/agent-workflow/skills/convert-agent/SKILL.md'
        changes = [lambda files: files.pop(skill),
                   lambda files: files.__setitem__(skill, (b'changed conversion skill', 0o644)),
                   lambda files: files.__setitem__(skill, (files[skill][0], 0o755))]
        for change in changes:
            with self.subTest(change=change), tempfile.TemporaryDirectory() as directory:
                result = self.verify_fixture(directory, change)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(skill, result.stderr)

    def test_claude_catalog_and_manifest_are_required_in_engine_archives(self):
        for name in ('.claude-plugin/marketplace.json', 'plugins/agent-workflow/.claude-plugin/plugin.json'):
            for missing in (True, False):
                def change(files):
                    if missing:
                        files.pop(name)
                    else:
                        files[name] = (b'{"name":"foreign-plugin"}', 0o644)
                with self.subTest(asset=name, missing=missing), tempfile.TemporaryDirectory() as directory:
                    result = self.verify_fixture(directory, change)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(name, result.stderr)

class EvidenceTests(unittest.TestCase):
    def setUp(self):
        self.expected = {'scenario': 'native-codex-smoke', 'provider': 'codex-cli', 'authentication': 'native', 'os': 'linux', 'arch': 'amd64'}
        self.policy = {'version': '0.2.0', 'required_evidence': [self.expected], 'publication_repositories': []}
        self.record = dict(self.expected, engine={'commit': 'a' * 40, 'version': '0.2.0', 'dirty': 'false', 'source_fingerprint': 'b' * 64},
                           configuration_fingerprint='c' * 64, started='2026-10-17T01:00:00Z', finished='2026-10-17T01:01:00Z',
                           provider_versions={'codex-cli': '0.173.0'}, assertions={'workflow_succeeded': True, 'response_marker': True, 'usage_observed': True})
        self.report = {'candidate': 'a' * 40, 'source_fingerprint': 'b' * 64, 'reviewed': True, 'records': [self.record]}

    def validate(self):
        return gate.validate_evidence(self.report, self.policy, 'a' * 40, 'b' * 64)

    def test_complete_evidence(self):
        self.assertEqual(self.validate(), 1)

    def test_reject_missing_failed_stale_dirty_and_private_evidence(self):
        cases = []
        for key, value in [('candidate', 'other'), ('source_fingerprint', 'other'), ('reviewed', False), ('records', [])]:
            report = copy.deepcopy(self.report)
            report[key] = value
            cases.append(report)
        for change in [{'authentication': 'gateway'}, {'provider': 'claude-sdk'}, {'error': 'failed'}, {'artifacts': ['/private/path']}, {'assertions': {}},
                       {'engine': dict(self.record['engine'], dirty='true')},
                       {'engine': dict(self.record['engine'], version='0.1.0')}, {'provider_versions': {}}]:
            report = copy.deepcopy(self.report)
            report['records'][0].update(change)
            cases.append(report)
        report = copy.deepcopy(self.report)
        report['records'].append(copy.deepcopy(self.record))
        cases.append(report)
        for report in cases:
            with self.subTest(report=report), self.assertRaises(gate.GateError):
                gate.validate_evidence(report, self.policy, 'a' * 40, 'b' * 64)

    def test_unreported_native_claude_version_is_rejected(self):
        self.expected.update(provider='claude-cli', scenario='native-claude-smoke')
        self.record.update(self.expected)
        self.record['provider_versions'] = {'claude-cli': 'unavailable'}
        with self.assertRaises(gate.GateError):
            self.validate()

    def test_policy_does_not_claim_deferred_or_unsupported_capabilities(self):
        policy = json.loads((gate.ROOT / 'release/policy.json').read_text())
        self.assertEqual(len(policy['required_evidence']), 17)
        self.assertEqual({(row['os'], row['arch']) for row in policy['required_evidence']},
                         {('linux', 'amd64')})
        self.assertEqual(policy['required_runtime_recovery'], [
            {'os': 'linux', 'arch': 'amd64', 'runtime': 'docker'},
            {'os': 'linux', 'arch': 'amd64', 'runtime': 'podman'}])
        for row in policy['required_evidence']:
            scenario = json.loads((gate.ROOT / 'conformance/scenarios' / (row['scenario'] + '.json')).read_text())
            self.assertFalse(row['os'] == 'darwin' and row.get('runtime'))
            self.assertFalse(row['provider'] == 'codex-cli' and scenario.get('managed_policy_required'))
            self.assertIn(row['arch'], ['amd64', 'arm64'])

class IdentityTests(unittest.TestCase):
    def test_fingerprint_covers_dockerfiles_modes_and_arbitrary_tracked_inputs(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            subprocess.run(['git', 'init', '-q', directory], check=True)
            path = root / 'worker.Dockerfile'
            path.write_text('FROM scratch\n')
            subprocess.run(['git', 'add', '.'], cwd=root, check=True)
            original = source_fingerprint(root)
            path.write_text('FROM changed\n')
            self.assertNotEqual(original, source_fingerprint(root))
            path.write_text('FROM scratch\n')
            path.chmod(0o755)
            self.assertNotEqual(original, source_fingerprint(root))
            path.chmod(0o644)
            self.assertEqual(original, source_fingerprint(root))
            (root / 'untracked').write_text('unrelated')
            self.assertEqual(original, source_fingerprint(root))

    def test_signed_unsigned_and_untrusted_tags(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            home = root / 'gpg'
            home.mkdir(mode=0o700)
            env = dict(os.environ, GNUPGHOME=str(home))
            def run(*args):
                return subprocess.check_output(args, cwd=root, env=env, stderr=subprocess.DEVNULL, text=True)
            run('gpg', '--batch', '--passphrase', '', '--quick-generate-key', 'Release Test <test@example.invalid>', 'rsa2048', 'sign', '1d')
            fingerprint = next(line.split(':')[9] for line in run('gpg', '--with-colons', '--list-keys').splitlines() if line.startswith('fpr:'))
            key = root / 'key.asc'
            key.write_text(run('gpg', '--armor', '--export', fingerprint))
            run('git', 'init', '-q')
            run('git', '-c', 'user.name=Test', '-c', 'user.email=test@example.invalid', 'commit', '--no-gpg-sign', '--allow-empty', '-qm', 'fixture')
            run('git', '-c', 'user.name=Test', '-c', 'user.email=test@example.invalid', '-c', 'user.signingkey=' + fingerprint, 'tag', '-s', 'v0.2.0', '-m', 'signed fixture')
            run('git', 'tag', 'unsigned')
            with patch.object(gate, 'ROOT', root):
                command = ['git', 'verify-tag', '--raw', 'v0.2.0']
                self.assertEqual(gate.trusted_signature(command, [key], [fingerprint]), fingerprint)
                with self.assertRaises(gate.GateError):
                    gate.trusted_signature(command, [key], ['0' * 40])
                with self.assertRaises(gate.GateError):
                    gate.trusted_signature(['git', 'verify-tag', '--raw', 'unsigned'], [key], [fingerprint])
            run('gpgconf', '--kill', 'gpg-agent')

class WorkerPackagingTests(unittest.TestCase):
    def test_ci_fixture_contains_transitive_bridge_modules(self):
        root = Path(__file__).resolve().parents[1]
        rules = [line.strip() for line in (root / '.dockerignore').read_text().splitlines()
                 if line.strip() and not line.lstrip().startswith('#')]
        copied = {}
        for line in (root / 'images/worker.Dockerfile').read_text().splitlines():
            if not line.startswith('COPY '):
                continue
            words = shlex.split(line, comments=True)
            if len(words) == 3 and words[0] == 'COPY' and words[2].startswith('/opt/agent-workflow/bridge/'):
                copied[Path(words[2]).name] = root / words[1]
        pending = ['bridge.mjs']
        visited = set()
        while pending:
            name = pending.pop()
            if name in visited:
                continue
            visited.add(name)
            self.assertIn(name, copied, 'bridge import missing from the CI fixture: ' + name)
            source = copied[name]
            excluded = True
            for rule in rules:
                if fnmatch.fnmatchcase(source.relative_to(root).as_posix(), rule.lstrip('!').rstrip('/')):
                    excluded = not rule.startswith('!')
            self.assertFalse(excluded, 'bridge module excluded from build context: ' + name)
            pending.extend(re.findall(r"from\s+['\"]\./([^'\"]+)['\"]", source.read_text()))

    def test_npm_archive_integrity_rejects_modified_and_unpinned_inputs(self):
        import base64
        root = Path(__file__).resolve().parents[1]
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory) / 'npm.tgz'
            original = b'fixture npm archive'
            archive.write_bytes(original)
            integrity = 'sha512-' + base64.b64encode(hashlib.sha512(original).digest()).decode()
            command = ['node', str(root / 'images/verify-npm-tarball.mjs'), str(archive)]
            self.assertEqual(subprocess.run(command + [integrity], capture_output=True).returncode, 0)
            archive.write_bytes(original + b'modified')
            self.assertNotEqual(subprocess.run(command + [integrity], capture_output=True).returncode, 0)
            for invalid in ['', 'sha512-', 'sha256-' + integrity.split('-', 1)[1]]:
                self.assertNotEqual(subprocess.run(command + [invalid], capture_output=True).returncode, 0)

    def test_runtime_timestamp_controls_build_and_save_images(self):
        root = Path(__file__).resolve().parents[1]
        pins = json.loads((root / 'images/pins.json').read_text())
        image = 'sha256:' + '1' * 64
        labels = {'agent-workflow.guardian-protocol': pins['guardian_protocol'],
                  'agent-workflow.bridge-protocol': pins['bridge_protocol'],
                  'agent-workflow.claude-sdk': pins['claude_sdk'],
                  'agent-workflow.codex-cli': pins['codex_cli']}
        for runtime in ['podman', 'docker']:
            with self.subTest(runtime=runtime), tempfile.TemporaryDirectory() as directory:
                builds = []
                def run(command, **kwargs):
                    self.assertEqual(command[0], runtime)
                    if command[1] in ['build', 'buildx']:
                        builds.append(command)
                        self.assertIn('NPM_VERSION=' + pins['npm_cli'], command)
                        self.assertIn('NPM_INTEGRITY=' + pins['npm_cli_integrity'], command)
                        source_epoch = any(arg.startswith('SOURCE_DATE_EPOCH=') for arg in command)
                        # Podman/Buildah derives --source-date-epoch from the
                        # build arg and refuses it alongside --timestamp.
                        if runtime == 'podman' and source_epoch and '--timestamp' in command:
                            raise subprocess.CalledProcessError(125, command, stderr='ambiguous timestamps')
                        if runtime == 'podman':
                            self.assertEqual(command[command.index('--timestamp') + 1], '1234567890')
                        else:
                            self.assertIn('SOURCE_DATE_EPOCH=1234567890', command)
                            self.assertIn('type=docker,rewrite-timestamp=true', command)
                        Path(command[command.index('--iidfile') + 1]).write_text(image)
                    elif command[1] == 'save':
                        self.assertEqual(command[-1], image)
                        Path(command[command.index('--output') + 1]).write_bytes(b'fixture archive')
                    else:
                        self.fail('unexpected runtime command: ' + repr(command))
                    return subprocess.CompletedProcess(command, 0)
                def output(command, **kwargs):
                    if command[0] == 'git':
                        self.assertEqual(command[1:], ['show', '-s', '--format=%ct', 'HEAD'])
                        return '1234567890\n'
                    self.assertEqual(command, [runtime, 'image', 'inspect', image])
                    return json.dumps([{'Config': {'Labels': labels, 'User': '65532:65532'}}])
                argv = ['build-worker-image.py', '--runtime', runtime, '--arch', 'amd64', '--output', directory]
                with patch.object(sys, 'argv', argv), patch('subprocess.run', side_effect=run), \
                     patch('subprocess.check_output', side_effect=output), patch('sys.stdout', new=io.StringIO()):
                    runpy.run_path(str(root / 'scripts/build-worker-image.py'), run_name='__main__')
                self.assertEqual(len(builds), 1)
                report = json.loads((Path(directory) / 'worker-linux-amd64.json').read_text())
                self.assertEqual(report['image'], image)
                self.assertEqual(report['archive_sha256'], hashlib.sha256(b'fixture archive').hexdigest())

    def test_ci_fixture_verifier_rejects_package_manager_payloads_and_links(self):
        verifier = module('verify-worker-image')
        pins = json.loads((Path(__file__).resolve().parents[1] / 'images/pins.json').read_text())
        image = 'sha256:' + '1' * 64
        real_run = subprocess.run
        for remnant in [None, 'npm-command', 'npx-link', 'npm-payload', 'yarn-payload']:
            with self.subTest(remnant=remnant), tempfile.TemporaryDirectory() as directory:
                fixture = Path(directory)
                binaries = fixture / 'bin'
                binaries.mkdir()
                tools = {
                    'go': 'if [ "$2" = GOVERSION ]; then printf "%s\\n" ' + shlex.quote(pins['go_toolchain']) + '; else printf "0\\n"; fi',
                    'codex': 'printf "%s\\n" ' + shlex.quote('codex-cli ' + pins['codex_cli']),
                    'node': 'exit 0', 'git': 'exit 0', 'bash': 'exit 0',
                }
                for name, body in tools.items():
                    command = binaries / name
                    command.write_text('#!/bin/sh\n' + body + '\n')
                    command.chmod(0o755)
                if remnant == 'npm-command':
                    command = binaries / 'npm'
                    command.write_text('#!/bin/sh\nexit 0\n')
                    command.chmod(0o755)
                if remnant == 'npx-link':
                    link = fixture / 'usr/local/bin/npx'
                    link.parent.mkdir(parents=True)
                    link.symlink_to('missing-npx')
                if remnant == 'npm-payload':
                    (fixture / 'usr/local/lib/node_modules/npm/node_modules/tar').mkdir(parents=True)
                if remnant == 'yarn-payload':
                    (fixture / 'opt/yarn-fixture').mkdir(parents=True)
                observed = []
                def run(command, **kwargs):
                    if command[:3] == ['go', 'test', '-c']:
                        return subprocess.CompletedProcess(command, 0)
                    observed.append(command)
                    self.assertIn('--network', command)
                    self.assertEqual(command[command.index('--network') + 1], 'none')
                    if '-ec' in command:
                        shell = command[-1].replace('/usr/local', str(fixture / 'usr/local')).replace('/opt/yarn-', str(fixture / 'opt/yarn-'))
                        return real_run(['/bin/sh', '-ec', shell], env={'PATH': str(binaries)}, capture_output=True, check=True)
                    return subprocess.CompletedProcess(command, 0)
                with patch.object(sys, 'argv', ['verify-worker-image.py', '--runtime', 'docker', '--image', image]), \
                     patch.object(verifier.subprocess, 'run', side_effect=run):
                    if remnant is None:
                        verifier.main()
                        self.assertEqual(len(observed), 2, 'clean fixture must reach fake SDK checks')
                    else:
                        with self.assertRaises(subprocess.CalledProcessError):
                            verifier.main()
                        self.assertEqual(len(observed), 1, 'package manager remnants must stop before SDK checks')

    def test_guardian_builds_from_dockerfile_copy_context(self):
        root = Path(__file__).resolve().parents[1]
        rules = [line.strip() for line in (root / '.dockerignore').read_text().splitlines()
                 if line.strip() and not line.lstrip().startswith('#')]
        def ignored(path):
            relative = path.relative_to(root).as_posix()
            excluded = False
            for rule in rules:
                if fnmatch.fnmatchcase(relative, rule.lstrip('!').rstrip('/')):
                    excluded = not rule.startswith('!')
            return excluded
        with tempfile.TemporaryDirectory(prefix='worker-guardian-context-') as directory:
            # macOS temporary roots can include symlinks; compare real paths.
            context = Path(directory).resolve() / 'src'
            context.mkdir()
            stage = None
            copies = 0
            # Materialize the Dockerfile's restricted sources, so the checkout
            # cannot accidentally supply a missing transitive package.
            for line in (root / 'images/worker.Dockerfile').read_text().splitlines():
                if not line.startswith(('FROM ', 'COPY ')):
                    continue
                words = shlex.split(line, comments=True)
                if words[0] == 'FROM':
                    stage = words[-1]
                if stage != 'guardian' or words[0] != 'COPY':
                    continue
                self.assertFalse(words[1].startswith('--'), 'unsupported guardian COPY syntax')
                destination = context / words[-1]
                self.assertTrue(destination.resolve().is_relative_to(context))
                for source in words[1:-1]:
                    source = root / source
                    for path in [source, *source.parents]:
                        if path == root:
                            break
                        self.assertFalse(ignored(path), f'{path.relative_to(root)} excluded by .dockerignore')
                    if source.is_dir():
                        shutil.copytree(source, destination, dirs_exist_ok=True,
                                        ignore=lambda directory, names: [name for name in names
                                            if ignored(Path(directory) / name)])
                    else:
                        destination.mkdir(parents=True, exist_ok=True)
                        shutil.copy2(source, destination / source.name)
                    copies += 1
            self.assertGreater(copies, 0, 'guardian stage must copy its build sources')
            # The copied Docker context has no Git metadata. Ignore unrelated
            # ancestor repositories while testing its offline dependency closure.
            result = subprocess.run(
                ['go', 'build', '-trimpath', '-buildvcs=false', '-o', str(Path(directory) / 'guardian'), './cmd/agent-workflow-guardian'],
                cwd=context, capture_output=True, text=True, timeout=120,
                env=dict(os.environ, CGO_ENABLED='0', GOOS='linux', GOARCH='amd64',
                         GOWORK='off', GOPROXY='off', GOTOOLCHAIN='auto'))
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

class PublicationTests(unittest.TestCase):
    def test_draft_retry_and_conflicts(self):
        draft = {'draft': True, 'tag_name': 'v0.2.0', 'target_commitish': 'abc', 'assets': [{'name': 'one'}]}
        publisher.compatible_draft(draft, 'v0.2.0', 'abc', {'one': 'digest', 'two': 'digest'})
        for change in [{'draft': False}, {'target_commitish': 'wrong'}, {'assets': [{'name': 'foreign'}]},
                       {'assets': [{'name': 'one'}, {'name': 'one'}]}]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                publisher.compatible_draft(dict(draft, **change), 'v0.2.0', 'abc', {'one': 'digest'})


    def test_publication_rejects_ci_fixture_assets_before_external_effects(self):
        for name in ['worker-linux-amd64.json', 'worker-linux-arm64.tar.gz',
                     'registry.json', 'image-amd64-provenance.jsonl']:
            with self.subTest(name=name), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / name).write_text('fixture')
                with patch.object(publisher, 'git', return_value='b' * 40):
                    with self.assertRaisesRegex(ValueError, 'CI fixture images'):
                        publisher.inventory(root, 'v0.2.0')
                with self.assertRaisesRegex(ValueError, 'CI fixture images'):
                    publisher.checksums(root, 'v0.2.0')
                (root / 'release-manifest.json').write_text(json.dumps({
                    'commit': 'b' * 40, 'assets': {name: 'fixture'},
                }))
                with patch.object(publisher, 'validate_certified', side_effect=AssertionError('external effect')):
                    with self.assertRaisesRegex(ValueError, 'unsupported image or registry'):
                        publisher.publish(root, 'v0.2.0')

    def test_publication_rejects_registry_manifest_before_external_effects(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'release-manifest.json').write_text(json.dumps({
                'commit': 'b' * 40, 'assets': {}, 'registry': {},
            }))
            with patch.object(publisher, 'validate_certified', side_effect=AssertionError('external effect')):
                with self.assertRaisesRegex(ValueError, 'unsupported image or registry'):
                    publisher.publish(root, 'v0.2.0')


class GateRejectionTests(unittest.TestCase):
    def test_version_mismatch(self):
        for tag, version in [('v0.1.0', '0.2.0'), ('v0.2.0', '0.1.0'), ('v0.2.0-rc1', '0.2.0')]:
            with self.subTest(tag=tag, version=version), self.assertRaises(gate.GateError):
                gate.validate_version(tag, {'version': '0.2.0'}, 'const Version = "' + version + '"')

    def test_remote_checks_use_only_release_and_ci_reads(self):
        # Administrative endpoints are deliberately absent: protection and
        # immutable-release configuration belong to one-time repository setup.
        response = {
            'repos/example/repo': {'full_name': 'example/repo', 'private': False, 'default_branch': 'main'},
            'repos/example/repo/actions/workflows/test.yml/runs?head_sha=abc&event=push&per_page=100': {
                'workflow_runs': [{'head_branch': 'main', 'status': 'completed', 'conclusion': 'success'}]},
        }
        policy = {'repository': 'example/repo', 'version': '0.2.0'}
        with patch.object(gate, 'api', side_effect=lambda path: response[path]), patch.object(gate, 'existing_release', return_value=None):
            gate.validate_remote(policy, 'abc')
            key = 'repos/example/repo/actions/workflows/test.yml/runs?head_sha=abc&event=push&per_page=100'
            for conclusion in ['failure', 'cancelled', 'skipped', None]:
                response[key]['workflow_runs'][0]['conclusion'] = conclusion
                with self.subTest(conclusion=conclusion), self.assertRaises(gate.GateError):
                    gate.validate_remote(policy, 'abc')
            response[key]['workflow_runs'][0]['conclusion'] = 'success'
            for change in [{'head_branch': 'candidate'}, {'status': 'in_progress'}]:
                saved = response[key]['workflow_runs'][0]
                response[key]['workflow_runs'] = [dict(saved, **change)]
                with self.subTest(change=change), self.assertRaises(gate.GateError):
                    gate.validate_remote(policy, 'abc')
                response[key]['workflow_runs'] = [saved]
            response[key]['workflow_runs'] = []
            with self.assertRaises(gate.GateError):
                gate.validate_remote(policy, 'abc')
        for release in [{'draft': False}, {'draft': True, 'target_commitish': 'another-commit'}]:
            with patch.object(gate, 'existing_release', return_value=release):
                with self.subTest(release=release), self.assertRaises(gate.GateError):
                    gate.validate_remote(policy, 'abc')

    def test_remote_release_read_errors_remain_failures(self):
        result = subprocess.CompletedProcess([], 1, stdout='', stderr='HTTP 403: denied')
        with patch.object(gate.subprocess, 'run', return_value=result):
            with self.assertRaises(gate.GateError):
                gate.existing_release('example/repo', 'v0.2.0')

    def test_missing_runtime_certification(self):
        fixture = EvidenceTests()
        fixture.setUp()
        fixture.policy['required_runtime_recovery'] = [{'os': 'linux', 'arch': 'amd64', 'runtime': 'docker'}]
        with self.assertRaises(gate.GateError):
            fixture.validate()

    def test_newer_toolchain_is_rejected_before_packaging(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            command = root / 'go'
            command.write_text('#!/bin/sh\nif [ "$1" = run ]; then printf \'%s\\n\' \'{"version":"0.2.0","go":"go99.0.0"}\'; fi\n')
            command.chmod(0o755)
            result = subprocess.run(['python3', str(Path(__file__).with_name('build-release.py')), '--output', str(root / 'dist')],
                env=dict(os.environ, PATH=str(root) + os.pathsep + os.environ['PATH']), capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('release requires pinned Go toolchain', result.stderr)
            self.assertFalse(list((root / 'dist').glob('*.tar.gz')))

    def test_altered_archive_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'asset.tar.gz').write_bytes(b'changed')
            (root / 'SHA256SUMS').write_text('0' * 64 + '  asset.tar.gz\n')
            result = subprocess.run(['python3', str(Path(__file__).with_name('verify-release.py')), directory], capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('checksum mismatch', result.stderr)

if __name__ == '__main__':
    unittest.main()
