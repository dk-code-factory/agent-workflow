#!/usr/bin/env python3
"""Set up release environments or explicitly enable approved PR pre-release candidates."""
import argparse
import json
from pathlib import Path
import subprocess
from urllib.parse import quote

REPO = 'dk-code-factory/agent-workflow'
CODEX = Path('/home/dkropachev/.codex/accounts/dmitry.kropachev.dev+codex+1/auth.json')
CLAUDE = Path('/home/dkropachev/.config/agent-workflow/claude-oauth-token')

def api(method, path, data=None, missing=False):
    command = ['gh', 'api', '--method', method, path]
    if data is not None:
        command += ['--input', '-']
    result = subprocess.run(command, input=json.dumps(data) if data is not None else None, text=True, capture_output=True)
    if missing and result.returncode and 'HTTP 404' in result.stderr:
        return None
    if result.returncode:
        raise ValueError('GitHub environment operation failed: ' + method + ' ' + path)
    return json.loads(result.stdout) if result.stdout.strip() else None

def pages(path, field):
    result = []
    page = 1
    while True:
        values = api('GET', path + ('&' if '?' in path else '?') + 'per_page=100&page=' + str(page))[field]
        result.extend(values)
        if len(values) < 100:
            return result
        page += 1

def configure(name, reviewer=None, allow_pr=False):
    path = 'repos/' + REPO + '/environments/' + quote(name, safe='')
    current = api('GET', path, missing=True) or {}
    if allow_pr and current.get('deployment_branch_policy') != {'protected_branches': False, 'custom_branch_policies': True}:
        raise ValueError('PR migration requires existing custom deployment policies; reconcile the environment explicitly')
    rules = current.get('protection_rules', [])
    # Custom protection rules are not overwritten by the environment PUT API.
    body = {'deployment_branch_policy': {'protected_branches': False, 'custom_branch_policies': True},
            'can_admins_bypass': current.get('can_admins_bypass', False)}
    for rule in rules:
        if rule['type'] == 'wait_timer':
            body['wait_timer'] = rule['wait_timer']
        if rule['type'] == 'required_reviewers':
            body['reviewers'] = [{'type': r['type'], 'id': r['reviewer']['id']} for r in rule['reviewers']]
            body['prevent_self_review'] = rule.get('prevent_self_review', False)
    if reviewer:
        reviewers = body.setdefault('reviewers', [])
        entry = {'type': 'User', 'id': reviewer}
        if entry not in reviewers:
            reviewers.append(entry)
        body['prevent_self_review'] = False
    existing = pages(path + '/deployment-branch-policies', 'branch_policies') if (current.get('deployment_branch_policy') or {}).get('custom_branch_policies') else []
    allowed = {('tag', 'v*')}
    pr_policy = ('branch', 'refs/pull/*/merge')
    if name == 'pre-release':
        allowed.add(pr_policy)
    if allow_pr and name != 'pre-release':
        raise ValueError('PR policies are only supported on pre-release')
    if allow_pr and ('tag', 'v*') not in {(r.get('type'), r['name']) for r in existing}:
        raise ValueError('PR migration requires the existing v* tag policy; reconcile the environment explicitly')
    if any((r.get('type'), r['name']) not in allowed for r in existing):
        raise ValueError(name + ' has unrelated deployment policies; reconcile them explicitly before setup')
    api('PUT', path, body)
    required = {('tag', 'v*')} | ({pr_policy} if allow_pr else set())
    for kind, pattern in sorted(required - {(r.get('type'), r['name']) for r in existing}):
        api('POST', path + '/deployment-branch-policies', {'name': pattern, 'type': kind})
    return path

def upload(name, path):
    try:
        value = path.read_bytes()
    except OSError:
        raise ValueError('credential file unavailable for ' + name) from None
    if not value.strip():
        raise ValueError('credential file empty for ' + name)
    # Never include credentials in argv, errors, logs or environment variables.
    result = subprocess.run(['gh', 'secret', 'set', name, '--repo', REPO, '--env', 'pre-release'], input=value, capture_output=True)
    if result.returncode:
        raise ValueError('secret upload failed for ' + name)

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--apply', action='store_true')
    parser.add_argument('--allow-pr-pre-release', action='store_true', help='explicitly add refs/pull/*/merge to pre-release while preserving existing protections')
    parser.add_argument('--replace-credentials', action='store_true')
    parser.add_argument('--codex-auth-file', type=Path, default=CODEX)
    parser.add_argument('--claude-token-file', type=Path, default=CLAUDE)
    args = parser.parse_args()
    if not args.apply:
        print('Configure pre-release (two subscription secrets) and release-certification (dkropachev, self-review allowed); tag policies v*. Use --apply; opt-in --allow-pr-pre-release adds PR merges while preserving existing protections; existing secrets require --replace-credentials.')
        return
    info = api('GET', 'repos/' + REPO)
    if info['full_name'] != REPO or not info['permissions'].get('admin'):
        raise ValueError('repository administrator access required')
    if args.allow_pr_pre_release:
        if args.replace_credentials:
            raise ValueError('enable PR access separately from explicit credential rotation')
        configure('pre-release', allow_pr=True)
        print('PR pre-release merge policy enabled; certification and credentials were not changed.')
        return
    reviewer = api('GET', 'users/dkropachev')['id']
    path = configure('pre-release')
    configure('release-certification', reviewer)
    names = {s['name'] for s in pages(path + '/secrets', 'secrets')}
    for name, file in [('CODEX_AUTH_JSON', args.codex_auth_file), ('CLAUDE_CODE_OAUTH_TOKEN', args.claude_token_file)]:
        if name not in names or args.replace_credentials:
            upload(name, file)
    print('Release environments configured; existing credentials preserved unless replacement was requested.')

if __name__ == '__main__':
    try:
        main()
    except (ValueError, OSError) as error:
        raise SystemExit('environment setup blocked: ' + str(error))
