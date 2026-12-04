"""Credential-free draft discovery and original-release recovery rejection tests."""
import copy
import base64
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
import zipfile

import recover_release as recovery
import release_drafts as drafts


class DraftLookupTests(unittest.TestCase):
    def response(self, value, code=0):
        return subprocess.CompletedProcess([], code, stdout=json.dumps(value), stderr='HTTP 403' if code else '')

    def test_draft_after_first_page_is_read_by_id(self):
        first = [{'tag_name': 'other', 'id': i} for i in range(100)]
        draft = {'id': 900, 'tag_name': 'v0.2.14', 'draft': True, 'assets': []}
        with patch.object(drafts.subprocess, 'run', side_effect=[self.response(first), self.response([draft]), self.response(draft)]) as call:
            self.assertEqual(drafts.find_release('owner/repo', 'v0.2.14'), draft)
        urls = [c.args[0][-1] for c in call.call_args_list]
        self.assertIn('page=2', urls[1])
        self.assertEqual(urls[2], 'repos/owner/repo/releases/900')

    def test_only_successful_empty_inventory_proves_absence(self):
        with patch.object(drafts.subprocess, 'run', return_value=self.response([])):
            self.assertIsNone(drafts.find_release('owner/repo', 'v0.2.14'))
        for responses in [[self.response({}, 1)], [self.response([{'id': 1, 'tag_name': 'v0.2.14'}]), self.response({}, 1)]]:
            with self.subTest(responses=responses), patch.object(drafts.subprocess, 'run', side_effect=responses), self.assertRaises(ValueError):
                drafts.find_release('owner/repo', 'v0.2.14')

    def test_duplicate_or_changed_release_never_permits_creation(self):
        row = {'id': 1, 'tag_name': 'v0.2.14'}
        for responses in [[self.response([row, dict(row, id=2)])], [self.response([row]), self.response(dict(row, tag_name='other'))]]:
            with self.subTest(responses=responses), patch.object(drafts.subprocess, 'run', side_effect=responses), self.assertRaises(ValueError):
                drafts.find_release('owner/repo', 'v0.2.14')


class RecoveryGatesTests(unittest.TestCase):
    def setUp(self):
        self.run = {'id': 12, 'run_attempt': 2, 'path': '.github/workflows/release.yml', 'event': 'push',
                    'head_branch': 'v0.2.14', 'head_sha': 'a' * 40, 'status': 'completed', 'conclusion': 'failure'}
        names = ['validate', 'checks / Pre-release Required', 'archives', 'CI fixture image (amd64)',
                 'CI fixture image (arm64)', 'provider-e2e', 'certify', 'publish']
        self.jobs = [{'name': name, 'status': 'completed', 'conclusion': 'failure' if name == 'publish' else 'success'} for name in names]

    def validate(self, run=None, jobs=None):
        recovery.validate_run(run or self.run, self.jobs if jobs is None else jobs, 'v0.2.14', 'a' * 40)

    def test_original_successful_prerequisites_and_failed_publisher_required(self):
        self.validate()
        for key, value in [('path', 'another.yml'), ('event', 'pull_request'), ('head_branch', 'v0.2.13'),
                           ('head_sha', 'b' * 40), ('status', 'in_progress'), ('conclusion', 'success')]:
            with self.subTest(key=key), self.assertRaises(ValueError):
                self.validate(dict(self.run, **{key: value}))
        for index in range(len(self.jobs)):
            with self.subTest(missing=index), self.assertRaises(ValueError):
                self.validate(jobs=self.jobs[:index] + self.jobs[index + 1:])
            for conclusion in ['skipped', 'cancelled', None, 'failure' if index != 7 else 'success']:
                jobs = copy.deepcopy(self.jobs)
                jobs[index]['conclusion'] = conclusion
                with self.subTest(index=index, conclusion=conclusion), self.assertRaises(ValueError):
                    self.validate(jobs=jobs)

    def test_local_or_tag_dispatch_cannot_publish_recovery(self):
        for context in [{}, {'GITHUB_ACTIONS': 'true', 'GITHUB_REPOSITORY': recovery.REPO,
                             'GITHUB_EVENT_NAME': 'workflow_dispatch', 'GITHUB_REF': 'refs/tags/v0.2.14',
                             'GITHUB_WORKFLOW_REF': recovery.WORKFLOW + '@refs/tags/v0.2.14'}]:
            with self.subTest(context=context), patch.dict(os.environ, context, clear=True), patch.object(recovery, 'api') as api, self.assertRaises(ValueError):
                recovery.validate_origin('v0.2.14', '12', Path('/unused'))
            api.assert_not_called()

    def test_original_artifact_paths_duplicates_and_overlap_rejected(self):
        for names in [['../report.json'], ['/report.json'], ['report.json', 'report.json'], ['foreign']]:
            with self.subTest(names=names), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                out = root / 'output'; out.mkdir()
                archive = root / 'archive.zip'
                with zipfile.ZipFile(archive, 'w') as stream:
                    for name in names:
                        stream.writestr(name, '{}')
                with self.assertRaises(ValueError):
                    recovery.extract_artifact(archive, out, {'report.json'})
                self.assertFalse((root / 'report.json').exists())
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary); out = root / 'output'; out.mkdir()
            (out / 'report.json').write_text('retained')
            archive = root / 'archive.zip'
            with zipfile.ZipFile(archive, 'w') as stream:
                stream.writestr('report.json', '{}')
            with self.assertRaises(ValueError):
                recovery.extract_artifact(archive, out, {'report.json'})
            self.assertEqual((out / 'report.json').read_text(), 'retained')

    def test_expired_or_digestless_original_artifacts_are_not_downloaded(self):
        for artifact in [{'expired': True, 'digest': 'sha256:' + 'a' * 64}, {'expired': False},
                         {'expired': False, 'digest': 'sha256:' + 'a' * 64, 'size_in_bytes': 1024**3}]:
            with patch.object(recovery.subprocess, 'run') as call, self.assertRaises(ValueError):
                recovery.download_artifact(artifact, Path('/unused'), set())
            call.assert_not_called()

    def test_only_exact_main_ci_can_admit_recovery(self):
        environment = {'GITHUB_ACTIONS': 'true', 'GITHUB_REPOSITORY': recovery.REPO,
                       'GITHUB_EVENT_NAME': 'workflow_dispatch', 'GITHUB_REF': 'refs/heads/main',
                       'GITHUB_WORKFLOW_REF': recovery.WORKFLOW + '@refs/heads/main', 'GITHUB_SHA': 'b' * 40}
        def git(*args, **kwargs):
            return '' if args[0] == 'status' else 'a' * 40
        ci = {'workflow_runs': [{'head_branch': 'main', 'conclusion': 'success', 'status': 'completed'}]}
        for change in [None, {'conclusion': 'failure'}, {'head_branch': 'other'}, {'status': 'in_progress'}]:
            response = copy.deepcopy(ci)
            if change:
                response['workflow_runs'][0].update(change)
            def api(path):
                if path == 'actions/runs/12':
                    return self.run
                self.assertIn('head_sha=' + 'b' * 40, path)
                return response
            with patch.dict(os.environ, environment, clear=True), patch.object(recovery, 'git', side_effect=git), \
                    patch.object(recovery, 'pages', return_value=self.jobs), patch.object(recovery, 'api', side_effect=api):
                if change:
                    with self.assertRaises(ValueError):
                        recovery.validate_origin('v0.2.14', '12', Path('/candidate'))
                else:
                    self.assertEqual(recovery.validate_origin('v0.2.14', '12', Path('/candidate')), self.run)

    def test_original_provenance_preserves_bytes_and_rejects_other_attempt(self):
        def bundle(invocation):
            statement = {'predicate': {'runDetails': {'metadata': {'invocationId': invocation}}}}
            return json.dumps({'dsseEnvelope': {'payload': base64.b64encode(json.dumps(statement).encode()).decode()}}).encode() + b'\n'
        wanted = bundle('https://github.com/' + recovery.REPO + '/actions/runs/12/attempts/2')
        foreign = bundle('https://github.com/' + recovery.REPO + '/actions/runs/12/attempts/1')
        for data, accepted in [(foreign + wanted, True), (foreign, False), (wanted + wanted, False)]:
            with self.subTest(accepted=accepted), tempfile.TemporaryDirectory() as temporary:
                artifact = Path(temporary) / 'artifact'
                def download(*args, **kwargs):
                    (Path(kwargs['cwd']) / 'bundle.jsonl').write_bytes(data)
                with patch.object(recovery.subprocess, 'run', side_effect=download):
                    if accepted:
                        self.assertEqual(recovery.original_bundle(artifact, self.run), wanted)
                    else:
                        with self.assertRaises(ValueError):
                            recovery.original_bundle(artifact, self.run)


if __name__ == '__main__':
    unittest.main()
