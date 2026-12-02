"""Deterministic authorization tests: every GitHub response is a fixture."""
import copy
import json
import os
import shutil
import subprocess
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import pr_prerelease as pr
import release_e2e as e2e
from test_release import module

environments = module('release-environments')


class PRPrereleaseTests(unittest.TestCase):
    def setUp(self):
        self.env = {'GITHUB_ACTIONS': 'true', 'GITHUB_REPOSITORY': pr.REPO, 'GITHUB_EVENT_NAME': 'pull_request',
                    'GITHUB_REF': 'refs/pull/42/merge', 'GITHUB_WORKFLOW_REF': pr.REPO + '/' + pr.WORKFLOW + '@refs/pull/42/merge',
                    'GITHUB_SHA': 'a' * 40, 'GITHUB_RUN_ID': '100', 'GITHUB_RUN_ATTEMPT': '1',
                    'GITHUB_ACTOR': 'writer', 'GITHUB_TRIGGERING_ACTOR': 'maintainer'}
        self.pull = {'number': 42, 'state': 'open', 'labels': [{'name': pr.LABEL}], 'merge_commit_sha': 'a' * 40, 'mergeable': True,
                     'head': {'repo': {'full_name': pr.REPO}, 'sha': 'b' * 40},
                     'base': {'repo': {'full_name': pr.REPO}, 'sha': 'c' * 40}}
        self.event = {'number': 42, 'action': 'labeled', 'label': {'name': pr.LABEL}, 'repository': {'full_name': pr.REPO},
                      'sender': {'login': 'writer'}, 'pull_request': copy.deepcopy(self.pull)}
        self.responses = {'pulls/42': self.pull, 'git/ref/pull/42/merge': {'ref': 'refs/pull/42/merge', 'object': {'type': 'commit', 'sha': 'a' * 40}},
                          'collaborators/writer/permission': {'permission': 'write'}, 'collaborators/maintainer/permission': {'permission': 'maintain'}}

    def authorize(self):
        return pr.authorize(self.env, self.event, self.responses.__getitem__)

    def test_trusted_label_and_persistent_label_on_push_and_reopen(self):
        for action in ['labeled', 'synchronize', 'reopened']:
            self.event['action'] = action
            self.assertEqual(self.authorize()['candidate'], self.env['GITHUB_SHA'])
        self.env['GITHUB_RUN_ATTEMPT'] = '2'
        self.assertEqual(self.authorize()['run_attempt'], '2')

    def test_platform_identity_cannot_be_replaced_by_custom_environment(self):
        for key, value in [('GITHUB_ACTIONS', ''), ('GITHUB_EVENT_NAME', 'pull_request_target'), ('GITHUB_REPOSITORY', 'fork/repo'),
                           ('GITHUB_SHA', 'development'), ('GITHUB_REF', 'refs/heads/main'), ('GITHUB_RUN_ID', ''),
                           ('GITHUB_RUN_ATTEMPT', '0'), ('GITHUB_WORKFLOW_REF', pr.REPO + '/other.yml@refs/pull/42/merge'),
                           ('GITHUB_ACTOR', 'other'), ('GITHUB_TRIGGERING_ACTOR', '')]:
            with self.subTest(key=key), patch.dict(self.env, {key: value}), self.assertRaises(ValueError):
                self.authorize()

    def test_untrusted_sender_or_rerun_actor_is_rejected_even_with_author_association(self):
        self.event['pull_request']['author_association'] = 'OWNER'
        for actor in ['writer', 'maintainer']:
            for permission in ['read', 'triage', None]:
                with self.subTest(actor=actor, permission=permission), patch.dict(self.responses, {'collaborators/' + actor + '/permission': {'permission': permission}}), self.assertRaises(ValueError):
                    self.authorize()

    def test_closed_unlabeled_forked_and_changed_candidates_fail_fresh_revalidation(self):
        changes = [lambda p: p.update(state='closed'), lambda p: p.update(labels=[]), lambda p: p.update(mergeable=None),
                   lambda p: p.update(merge_commit_sha='d' * 40), lambda p: p['head'].update(sha='d' * 40),
                   lambda p: p['base'].update(sha='d' * 40), lambda p: p['head']['repo'].update(full_name='fork/repo')]
        for change in changes:
            changed = copy.deepcopy(self.pull)
            change(changed)
            with self.subTest(changed=changed), patch.dict(self.responses, {'pulls/42': changed}), self.assertRaises(ValueError):
                self.authorize()
        with patch.dict(self.responses, {'git/ref/pull/42/merge': {'ref': 'refs/pull/42/merge', 'object': {'type': 'commit', 'sha': 'd' * 40}}}), self.assertRaises(ValueError):
            self.authorize()

    def test_fork_event_other_label_and_unsupported_action_fail_before_api(self):
        for change in [lambda e: e.update(action='opened'), lambda e: e['label'].update(name='other'),
                       lambda e: e['pull_request']['head']['repo'].update(full_name='fork/repo'),
                       lambda e: e['pull_request'].update(labels=[])]:
            event = copy.deepcopy(self.event)
            change(event)
            with self.subTest(event=event), self.assertRaises(ValueError):
                pr.authorize(self.env, event, lambda path: self.fail('API called before event admission'))

    def test_setup_revalidates_before_reading_credentials_and_cleanup_does_not_need_live_label(self):
        with tempfile.TemporaryDirectory() as directory:
            event_path = Path(directory) / 'event.json'
            event_path.write_text(json.dumps(self.event))
            with patch.dict(os.environ, dict(self.env, GITHUB_EVENT_PATH=str(event_path), RUNNER_TEMP=directory), clear=True), patch.object(pr, 'api', side_effect=ValueError('revoked')) as admission, patch.object(e2e, 'credentials') as credentials:
                with self.assertRaises(ValueError):
                    e2e.setup(Path(directory) / 'state', Path(directory) / 'dist')
                credentials.assert_not_called()
                state = Path(directory) / 'release-provider-e2e'
                state.mkdir()
                (state / 'owner.json').write_text(json.dumps(pr.identity(self.env, self.event)))
                (state / 'credential').write_text('private-owned-credential')
                unrelated = Path(directory) / 'unrelated'
                unrelated.write_text('preserve')
                def remove_owned(command, **kwargs):
                    self.assertEqual(command, ['sudo', 'rm', '-rf', '--', str(state)])
                    self.assertEqual(kwargs, {'check': True})
                    self.assertEqual((state / 'credential').read_text(), 'private-owned-credential')
                    shutil.rmtree(state)
                admission.reset_mock()
                with patch.object(e2e.subprocess, 'run', side_effect=remove_owned) as remove:
                    e2e.cleanup(state)
                remove.assert_called_once()
                admission.assert_not_called()
                self.assertFalse(state.exists())
                self.assertEqual(unrelated.read_text(), 'preserve')

    def test_environment_migration_preserves_protection_and_is_explicit(self):
        current = {'can_admins_bypass': False, 'deployment_branch_policy': {'protected_branches': False, 'custom_branch_policies': True},
                   'protection_rules': [{'type': 'required_reviewers', 'prevent_self_review': True, 'reviewers': [{'type': 'Team', 'reviewer': {'id': 7}}]},
                                        {'type': 'wait_timer', 'wait_timer': 5}, {'type': 'custom', 'id': 8}]}
        policies = [{'name': 'v*', 'type': 'tag'}]
        calls = []
        def api(method, path, data=None, **kwargs):
            calls.append((method, path, data))
            if method == 'GET':
                return {'branch_policies': policies} if 'deployment-branch-policies' in path else current
            return {}
        with patch.object(environments, 'api', side_effect=api):
            environments.configure('pre-release')
            self.assertFalse(any(m == 'POST' for m, p, d in calls))
            calls.clear()
            environments.configure('pre-release', allow_pr=True)
            body = next(d for m, p, d in calls if m == 'PUT')
            self.assertEqual(body['reviewers'], [{'type': 'Team', 'id': 7}])
            self.assertTrue(body['prevent_self_review'])
            self.assertFalse(body['can_admins_bypass'])
            self.assertEqual(body['wait_timer'], 5)
            self.assertIn(('POST', 'repos/' + pr.REPO + '/environments/pre-release/deployment-branch-policies', {'name': 'refs/pull/*/merge', 'type': 'branch'}), calls)
            calls.clear()
            current['protection_rules'] = []
            environments.configure('pre-release', allow_pr=True)
            body = next(d for m, p, d in calls if m == 'PUT')
            self.assertNotIn('reviewers', body)
            self.assertNotIn('prevent_self_review', body)
            self.assertFalse(body['can_admins_bypass'])
            policies.append({'name': 'refs/pull/*/merge', 'type': 'branch'})
            with self.assertRaises(ValueError):
                environments.configure('release-certification')

    def test_pr_migration_requires_existing_custom_vtag_policies_before_mutation(self):
        custom = {'protected_branches': False, 'custom_branch_policies': True}
        cases = [
            ({'deployment_branch_policy': {'protected_branches': True, 'custom_branch_policies': False}}, []),
            ({}, []), ({'deployment_branch_policy': None}, []),
            ({'deployment_branch_policy': {'protected_branches': False, 'custom_branch_policies': False}}, []),
            ({'deployment_branch_policy': custom}, []),
            ({'deployment_branch_policy': custom}, [{'name': 'refs/pull/*/merge', 'type': 'branch'}]),
            ({'deployment_branch_policy': custom}, [{'name': 'v*', 'type': 'tag'}, {'name': 'main', 'type': 'branch'}]),
        ]
        for current, policies in cases:
            calls = []
            def api(method, path, data=None, **kwargs):
                calls.append(method)
                return {'branch_policies': policies} if 'deployment-branch-policies' in path else current
            with self.subTest(current=current, policies=policies), patch.object(environments, 'api', side_effect=api):
                with self.assertRaises(ValueError):
                    environments.configure('pre-release', allow_pr=True)
                self.assertTrue(calls)
                self.assertTrue(all(method == 'GET' for method in calls))

    def test_migration_entry_only_changes_pr_environment_without_secret_or_certification_setup(self):
        with patch('sys.argv', ['release-environments.py', '--apply', '--allow-pr-pre-release']), \
             patch.object(environments, 'api', return_value={'full_name': pr.REPO, 'permissions': {'admin': True}}) as api, \
             patch.object(environments, 'configure') as configure, patch.object(environments, 'upload') as upload:
            environments.main()
            api.assert_called_once_with('GET', 'repos/' + pr.REPO)
            configure.assert_called_once_with('pre-release', allow_pr=True)
            upload.assert_not_called()

    def test_api_timeout_or_failure_blocks_setup_before_credentials(self):
        with tempfile.TemporaryDirectory() as directory:
            event_path = Path(directory) / 'event.json'
            event_path.write_text(json.dumps(self.event))
            for failure in [subprocess.TimeoutExpired(['gh', 'api'], 30), subprocess.CompletedProcess([], 1, '', 'private diagnostics')]:
                with self.subTest(failure=type(failure).__name__), \
                     patch.dict(os.environ, dict(self.env, GITHUB_EVENT_PATH=str(event_path)), clear=True), \
                     patch.object(pr.subprocess, 'run', side_effect=failure if isinstance(failure, Exception) else None, return_value=failure) as run, \
                     patch.object(e2e, 'credentials') as credentials:
                    with self.assertRaises((ValueError, subprocess.TimeoutExpired)):
                        e2e.setup(Path(directory) / 'state', Path(directory) / 'dist')
                    self.assertEqual(run.call_args.kwargs['timeout'], 30)
                    self.assertTrue(run.call_args.kwargs['capture_output'])
                    credentials.assert_not_called()
