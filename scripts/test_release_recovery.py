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

    def test_tag_runs_accept_only_the_known_skipped_recovery_jobs(self):
        skipped = [{'name': name, 'status': 'completed', 'conclusion': 'skipped'}
                   for name in ['recovery-prepare', 'recovery-publish']]
        self.validate(jobs=self.jobs + skipped)
        for index in range(len(skipped)):
            for change in [{'conclusion': 'success'}, {'conclusion': 'failure'}, {'status': 'in_progress'},
                           {'name': 'unknown-skipped-job'}]:
                jobs = copy.deepcopy(self.jobs + skipped)
                jobs[len(self.jobs) + index].update(change)
                with self.subTest(index=index, change=change), self.assertRaises(ValueError):
                    self.validate(jobs=jobs)

    def artifact(self, name, **changes):
        return dict({'name': name, 'workflow_run': {'id': 12, 'head_sha': 'a' * 40}}, **changes)

    def test_certification_selection_accepts_prior_attempts_and_rejects_ambiguity(self):
        first = self.artifact('certified-evidence-12-1')
        latest = self.artifact('certified-evidence-12-2')
        future = self.artifact('certified-evidence-12-3')
        self.assertEqual(recovery.certification_artifact([first, latest, future], self.run), latest)
        self.assertEqual(recovery.certification_artifact([first], self.run), first)
        for rows in [[], [future], [latest, latest],
                     [self.artifact(latest['name'], workflow_run={'id': 13, 'head_sha': 'a' * 40})],
                     [self.artifact(latest['name'], workflow_run={'id': 12, 'head_sha': 'b' * 40})]]:
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                recovery.certification_artifact(rows, self.run)

    def test_recovery_downloads_the_certified_earlier_e2e_attempt(self):
        artifacts = [self.artifact(name) for name in ['archives', 'certified-evidence-12-1',
                     'certified-evidence-12-2', 'provider-e2e-12-1', 'provider-e2e-12-2']]
        # A failed publisher can also be retried without rerunning certification.
        for current_attempt in [2, 3]:
            with self.subTest(current_attempt=current_attempt), tempfile.TemporaryDirectory() as temporary:
                out = Path(temporary) / 'output'
                def download(artifact, output, allowed):
                    if artifact['name'] == 'certified-evidence-12-2':
                        (output / 'conformance-evidence.json').write_text(json.dumps({
                            'origin': {'run_id': '12', 'run_attempt': '1'}}))
                with patch.object(recovery, 'validate_origin', return_value=dict(self.run, run_attempt=current_attempt)), \
                        patch.object(recovery, 'pages', return_value=artifacts), \
                        patch.object(recovery, 'download_artifact', side_effect=download) as downloads, \
                        patch.object(recovery, 'publisher') as publisher, \
                        patch.object(recovery, 'original_bundle', return_value=b'original\n'), \
                        patch.object(recovery, 'verify_files') as verify:
                    recovery.prepare('v0.2.14', '12', Path('/candidate'), out)
                self.assertEqual([call.args[0]['name'] for call in downloads.call_args_list],
                                 ['archives', 'certified-evidence-12-2', 'provider-e2e-12-1'])
                publisher.return_value.validate_certified.assert_called_once_with(out, 'v0.2.14', Path('/candidate'), '12')
                verify.assert_called_once_with(out, 'v0.2.14', Path('/candidate'))

    def test_recovery_rejects_foreign_or_future_certified_e2e_origins(self):
        artifacts = [self.artifact(name) for name in ['archives', 'certified-evidence-12-2']]
        for origin in [{}, {'run_id': '13', 'run_attempt': '1'}, {'run_id': '12', 'run_attempt': '3'},
                       {'run_id': '12', 'run_attempt': '0'}, {'run_id': '12', 'run_attempt': 'bad'},
                       {'run_id': '12', 'run_attempt': '1'}]:
            with self.subTest(origin=origin), tempfile.TemporaryDirectory() as temporary:
                out = Path(temporary) / 'output'
                def download(artifact, output, allowed):
                    if artifact['name'] == 'certified-evidence-12-2':
                        (output / 'conformance-evidence.json').write_text(json.dumps({'origin': origin}))
                with patch.object(recovery, 'validate_origin', return_value=self.run), \
                        patch.object(recovery, 'pages', return_value=artifacts), \
                        patch.object(recovery, 'download_artifact', side_effect=download), \
                        patch.object(recovery, 'publisher') as publisher, self.assertRaises(ValueError):
                    recovery.prepare('v0.2.14', '12', Path('/candidate'), out)
                publisher.assert_not_called()

    def test_finalized_selection_is_same_run_unambiguous_and_not_future(self):
        first = self.artifact('publication-assets-12-1')
        latest = self.artifact('publication-assets-12-2')
        self.assertIsNone(recovery.finalized_artifact([], self.run))
        self.assertEqual(recovery.finalized_artifact([first], self.run), first)
        self.assertEqual(recovery.finalized_artifact([first, latest], self.run), latest)
        for rows in [[latest, latest], [self.artifact('publication-assets-12-3')],
                     [self.artifact('publication-assets-12-bad')],
                     [self.artifact(first['name'], workflow_run={'id': 13, 'head_sha': 'a' * 40})],
                     [self.artifact(first['name'], workflow_run={'id': 12, 'head_sha': 'b' * 40})]]:
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                recovery.finalized_artifact(rows, self.run)

    def test_finalized_recovery_preserves_original_bytes_across_publisher_attempts(self):
        artifact = self.artifact('publication-assets-12-1')
        for attempt in [2, 3]:
            with self.subTest(attempt=attempt), tempfile.TemporaryDirectory() as temporary:
                out = Path(temporary) / 'output'
                retained = {'release-manifest.json': b'original manifest\n', 'SHA256SUMS': b'original checksums\n',
                            'archive-provenance.jsonl': b'original archive provenance\n',
                            'manifest-provenance.jsonl': b'original manifest provenance\n',
                            'agent-workflow-0.2.14-linux-amd64.tar.gz': b'original archive'}
                def download(selected, output, allowed):
                    self.assertEqual(selected, artifact)
                    for name, data in retained.items():
                        self.assertIn(name, allowed)
                        (output / name).write_bytes(data)
                with patch.object(recovery, 'validate_origin', return_value=dict(self.run, run_attempt=attempt, publication_finalized=True)), \
                        patch.object(recovery, 'pages', return_value=[artifact]), \
                        patch.object(recovery, 'download_artifact', side_effect=download) as downloads, \
                        patch.object(recovery, 'publisher') as publisher, \
                        patch.object(recovery, 'original_bundle', side_effect=AssertionError('fresh provenance')), \
                        patch.object(recovery, 'verify_files') as verify:
                    recovery.prepare('v0.2.14', '12', Path('/candidate'), out)
                downloads.assert_called_once()
                publisher.return_value.inventory.assert_not_called()
                publisher.return_value.checksums.assert_not_called()
                publisher.return_value.validate_certified.assert_called_once_with(out, 'v0.2.14', Path('/candidate'), '12')
                self.assertEqual(publisher.return_value.verify_attestation.call_count, 2)
                verify.assert_called_once_with(out, 'v0.2.14', Path('/candidate'))
                self.assertEqual({name: (out / name).read_bytes() for name in retained}, retained)

    def test_new_finalization_missing_artifact_cannot_use_legacy_reconstruction(self):
        with tempfile.TemporaryDirectory() as temporary, \
                patch.object(recovery, 'validate_origin', return_value=dict(self.run, publication_finalized=True)), \
                patch.object(recovery, 'pages', return_value=[]), \
                patch.object(recovery, 'download_artifact') as download, \
                patch.object(recovery, 'publisher') as publisher, self.assertRaisesRegex(ValueError, 'missing original finalized'):
            recovery.prepare('v0.2.14', '12', Path('/candidate'), Path(temporary) / 'output')
        download.assert_not_called()
        publisher.assert_not_called()

    def test_publisher_retry_consumes_finalized_job_artifact_without_regeneration(self):
        workflow = (recovery.ROOT / '.github/workflows/release.yml').read_text()
        finalize, publish = workflow.split('  finalize:\n', 1)[1].split('  publish:\n', 1)
        self.assertIn('needs: [archives, images, provider-e2e, certify]', finalize)
        self.assertLess(finalize.index('python3 scripts/verify-release.py dist'), finalize.index('uses: actions/upload-artifact@'))
        self.assertIn('name: publication-assets-${{ github.run_id }}-${{ github.run_attempt }}', finalize)
        self.assertIn('needs: [finalize]', publish)
        self.assertIn('name: ${{ needs.finalize.outputs.artifact }}', publish)
        self.assertIn('python3 scripts/publish-release.py publish', publish)
        for regeneration in ['attest-build-provenance', 'publish-release.py inventory', 'publish-release.py checksums', 'id-token: write']:
            self.assertNotIn(regeneration, publish)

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
                    with patch.object(recovery, 'pages', return_value=self.jobs + [
                            {'name': 'finalize', 'status': 'completed', 'conclusion': 'success'}]):
                        self.assertTrue(recovery.validate_origin('v0.2.14', '12', Path('/candidate'))['publication_finalized'])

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
