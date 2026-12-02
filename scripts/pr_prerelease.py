"""Authorize labeled same-repository PR candidates; never invokes providers."""
import json
import os
from pathlib import Path
import re
import subprocess
from urllib.parse import quote

REPO = 'dk-code-factory/agent-workflow'
LABEL = 'ci:pre-release'
WORKFLOW = '.github/workflows/release.yml'
ACTIONS = {'labeled', 'synchronize', 'reopened'}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def api(path):
    result = subprocess.run(['gh', 'api', 'repos/' + REPO + '/' + path], text=True, capture_output=True, timeout=30)
    require(result.returncode == 0, 'cannot verify current PR pre-release authorization')
    return json.loads(result.stdout)


def identity(environment=None, event=None):
    env = os.environ if environment is None else environment
    event = json.loads(Path(env['GITHUB_EVENT_PATH']).read_text()) if event is None else event
    number = event.get('number')
    ref = 'refs/pull/' + str(number) + '/merge'
    pr = event.get('pull_request', {})
    require(type(number) is int and number > 0 and env.get('GITHUB_ACTIONS') == 'true'
            and env.get('GITHUB_REPOSITORY') == REPO and env.get('GITHUB_EVENT_NAME') == 'pull_request'
            and env.get('GITHUB_REF') == ref and env.get('GITHUB_WORKFLOW_REF') == REPO + '/' + WORKFLOW + '@' + ref
            and re.fullmatch(r'[0-9a-f]{40}', env.get('GITHUB_SHA', ''))
            and re.fullmatch(r'[1-9][0-9]*', env.get('GITHUB_RUN_ID', ''))
            and re.fullmatch(r'[1-9][0-9]*', env.get('GITHUB_RUN_ATTEMPT', '')),
            'PR pre-release requires the repository pull_request merge candidate workflow')
    require(event.get('action') in ACTIONS and (event['action'] != 'labeled' or event.get('label', {}).get('name') == LABEL)
            and event.get('repository', {}).get('full_name') == REPO and pr.get('state') == 'open'
            and pr.get('number') == number and all(pr.get(side, {}).get('repo', {}).get('full_name') == REPO for side in ['head', 'base'])
            and LABEL in [label.get('name') for label in pr.get('labels', [])]
            and all(re.fullmatch(r'[0-9a-f]{40}', pr.get(side, {}).get('sha', '')) for side in ['head', 'base'])
            and event.get('sender', {}).get('login') == env.get('GITHUB_ACTOR') and bool(env.get('GITHUB_TRIGGERING_ACTOR')),
            'PR pre-release requires an open labeled same-repository PR and identified actors')
    return {'kind': 'pull_request', 'repository': REPO, 'workflow': WORKFLOW, 'run_id': env['GITHUB_RUN_ID'],
            'run_attempt': env['GITHUB_RUN_ATTEMPT'], 'ref': ref, 'candidate': env['GITHUB_SHA'], 'pull_request': number,
            'head': pr['head']['sha'], 'base': pr['base']['sha'], 'sender': env['GITHUB_ACTOR'],
            'triggering_actor': env['GITHUB_TRIGGERING_ACTOR']}


def authorize(environment=None, event=None, request=None):
    origin = identity(environment, event)
    request = api if request is None else request
    number = str(origin['pull_request'])
    for actor in {origin['sender'], origin['triggering_actor']}:
        permission = request('collaborators/' + quote(actor, safe='') + '/permission')
        require(permission.get('permission') in {'write', 'maintain', 'admin'}, 'PR pre-release requires current write, maintain or admin permission for both actors')
    pr = request('pulls/' + number)
    require(pr.get('state') == 'open' and pr.get('number') == origin['pull_request']
            and all(pr.get(side, {}).get('repo', {}).get('full_name') == REPO and pr[side].get('sha') == origin[side] for side in ['head', 'base'])
            and LABEL in [label.get('name') for label in pr.get('labels', [])]
            and pr.get('merge_commit_sha') == origin['candidate'] and pr.get('mergeable') is True,
            'PR pre-release candidate is obsolete, unlabeled, closed, forked or unmergeable')
    ref = request('git/ref/pull/' + number + '/merge')
    require(ref.get('ref') == origin['ref'] and ref.get('object', {}).get('type') == 'commit'
            and ref['object'].get('sha') == origin['candidate'], 'PR merge ref no longer matches this immutable candidate')
    return origin


def receipt_path():
    return Path(os.environ['RUNNER_TEMP']) / 'pr-pre-release-authorization.json'


if __name__ == '__main__':
    try:
        origin = authorize()
        require(subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip() == origin['candidate'], 'checkout differs from PR merge candidate')
        path = receipt_path()
        with open(path, 'w', opener=lambda p, flags: os.open(p, flags, 0o600)) as stream:
            stream.write(json.dumps(origin))
        print('Authorized ci:pre-release for PR ' + str(origin['pull_request']) + ' at ' + origin['candidate'])
    except (ValueError, OSError, KeyError, subprocess.SubprocessError):
        raise SystemExit('PR pre-release authorization blocked; verify label, actors, open PR and current merge candidate')
