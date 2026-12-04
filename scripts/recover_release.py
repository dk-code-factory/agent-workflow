"""Recover a failed publisher in release.yml using original artifacts and attestations.

Never builds artifacts, creates attestations, invokes providers or changes tags.
"""
import argparse
import base64
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import zipfile

from release_assets import release_asset_names, FINALIZATION_ASSETS
from release_lib import ROOT, git, sha256

REPO = 'dk-code-factory/agent-workflow'
WORKFLOW = REPO + '/.github/workflows/release.yml'


def require(condition, message):
    if not condition:
        raise ValueError(message)


def api(path):
    return json.loads(subprocess.check_output(['gh', 'api', 'repos/' + REPO + '/' + path], text=True))


def pages(path, key):
    result = []
    page = 1
    while True:
        values = api(path + ('&' if '?' in path else '?') + 'per_page=100&page=' + str(page))[key]
        result.extend(values)
        if len(values) < 100:
            return result
        page += 1


def validate_run(run, jobs, tag, commit):
    require(run.get('path') == '.github/workflows/release.yml' and run.get('event') == 'push'
            and run.get('head_branch') == tag and run.get('head_sha') == commit
            and run.get('status') == 'completed' and run.get('conclusion') == 'failure',
            'recovery requires a failed signed-tag release run for this candidate')
    required = {'validate', 'checks / Pre-release Required', 'archives', 'CI fixture image (amd64)',
                'CI fixture image (arm64)', 'provider-e2e', 'certify', 'publish'}
    require(required <= {j['name'] for j in jobs}, 'original release prerequisites are missing')
    recovery_jobs = {'recovery-prepare', 'recovery-publish'}
    require(all(j.get('status') == 'completed' and
                j.get('conclusion') == ('skipped' if j['name'] in recovery_jobs else
                                        'failure' if j['name'] == 'publish' else 'success') for j in jobs),
            'only the original publication job may have failed')


def validate_origin(tag, run_id, candidate):
    require(os.environ.get('GITHUB_ACTIONS') == 'true' and os.environ.get('GITHUB_REPOSITORY') == REPO
            and os.environ.get('GITHUB_EVENT_NAME') == 'workflow_dispatch'
            and os.environ.get('GITHUB_REF') == 'refs/heads/main'
            and os.environ.get('GITHUB_WORKFLOW_REF') == WORKFLOW + '@refs/heads/main',
            'recovery only accepts release.yml dispatched on main')
    require(re.fullmatch(r'v\d+\.\d+\.\d+', tag) and re.fullmatch(r'[1-9]\d*', str(run_id)),
            'invalid recovery tag or run ID')
    require(not git('status', '--porcelain', '--untracked-files=normal', root=candidate), 'candidate must be clean')
    commit = git('rev-parse', 'HEAD', root=candidate)
    require(commit == git('rev-parse', 'refs/tags/' + tag + '^{commit}', root=candidate), 'candidate tag mismatch')
    run = api('actions/runs/' + str(run_id))
    jobs = pages('actions/runs/' + str(run_id) + '/jobs?filter=latest', 'jobs')
    validate_run(run, jobs, tag, commit)
    require(str(run.get('id')) == str(run_id), 'original run identity mismatch')
    current = api('actions/workflows/test.yml/runs?event=push&head_sha=' + os.environ['GITHUB_SHA'] + '&per_page=100')['workflow_runs']
    require(current and current[0].get('head_branch') == 'main' and current[0].get('conclusion') == 'success'
            and current[0].get('status') == 'completed', 'recovery code requires successful exact-commit main CI')
    if any(job['name'] == 'finalize' for job in jobs):
        run = dict(run, publication_finalized=True)
    return run


def extract_artifact(archive, output, allowed):
    with zipfile.ZipFile(archive) as source:
        files = [entry for entry in source.infolist() if not entry.is_dir()]
        require(sum(entry.file_size for entry in files) <= 1024**3, 'recovery artifact is too large')
        require(len({entry.filename for entry in files}) == len(files), 'duplicate artifact entries')
        for entry in files:
            require(entry.filename in allowed and Path(entry.filename).name == entry.filename
                    and not (entry.external_attr >> 16 & 0o170000) == 0o120000,
                    'unexpected or unsafe original artifact entry')
            destination = output / entry.filename
            require(not destination.exists(), 'original artifact files overlap')
            with destination.open('xb') as stream:
                stream.write(source.read(entry))


def download_artifact(artifact, output, allowed):
    require(not artifact.get('expired') and re.fullmatch(r'sha256:[0-9a-f]{64}', artifact.get('digest', '')),
            'original artifact expired or has no digest')
    require(0 < artifact.get('size_in_bytes', 0) <= 512 * 1024**2, 'original artifact download exceeds recovery limit')
    with tempfile.TemporaryDirectory(prefix='recovery-download-', dir=output.parent) as temporary:
        archive = Path(temporary) / 'artifact.zip'
        with archive.open('wb') as stream:
            subprocess.run(['gh', 'api', 'repos/' + REPO + '/actions/artifacts/' + str(artifact['id']) + '/zip'],
                           check=True, stdout=stream)
        require('sha256:' + sha256(archive) == artifact['digest'], 'original artifact digest mismatch')
        extract_artifact(archive, output, allowed)


def original_bundle(artifact, run):
    with tempfile.TemporaryDirectory(prefix='recovery-provenance-', dir=artifact.parent.parent) as temporary:
        subprocess.run(['gh', 'attestation', 'download', str(artifact), '--repo', REPO], cwd=temporary, check=True)
        paths = list(Path(temporary).glob('*.jsonl'))
        require(len(paths) == 1, 'missing original provenance')
        expected = 'https://github.com/' + REPO + '/actions/runs/' + str(run['id']) + '/attempts/' + str(run['run_attempt'])
        matches = []
        for line in paths[0].read_bytes().splitlines(keepends=True):
            statement = json.loads(base64.b64decode(json.loads(line)['dsseEnvelope']['payload']))
            if statement.get('predicate', {}).get('runDetails', {}).get('metadata', {}).get('invocationId') == expected:
                matches.append(line)
        require(len(matches) == 1, 'missing or ambiguous same-run publication provenance')
        # Preserve original bundle bytes: the original manifest includes their hash.
        return matches[0]


def publisher():
    spec = importlib.util.spec_from_file_location('recovery_publisher', ROOT / 'scripts/publish-release.py')
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result


def select_artifact(artifacts, name, run):
    selected = [row for row in artifacts if row['name'] == name]
    require(len(selected) == 1, 'missing or ambiguous original artifact: ' + name)
    artifact = selected[0]
    require(artifact.get('workflow_run', {}).get('head_sha') == run['head_sha']
            and artifact.get('workflow_run', {}).get('id') == run['id'], 'artifact candidate/run mismatch')
    return artifact


def certification_artifact(artifacts, run):
    prefix = 'certified-evidence-' + str(run['id']) + '-'
    attempts = [int(row['name'][len(prefix):]) for row in artifacts
                if row['name'].startswith(prefix)
                and re.fullmatch(r'[1-9]\d*', row['name'][len(prefix):])
                and int(row['name'][len(prefix):]) <= int(run['run_attempt'])]
    require(attempts, 'missing original certification artifact')
    return select_artifact(artifacts, prefix + str(max(attempts)), run)


def finalized_artifact(artifacts, run):
    prefix = 'publication-assets-' + str(run['id']) + '-'
    candidates = [row for row in artifacts if row['name'].startswith(prefix)]
    if not candidates:
        return None  # Older signed candidates predate finalized-byte retention.
    require(all(re.fullmatch(r'[1-9]\d*', row['name'][len(prefix):])
                and int(row['name'][len(prefix):]) <= int(run['run_attempt'])
                for row in candidates), 'invalid publication artifact attempt')
    attempt = max(int(row['name'][len(prefix):]) for row in candidates)
    return select_artifact(artifacts, prefix + str(attempt), run)


def prepare(tag, run_id, candidate, output):
    run = validate_origin(tag, run_id, candidate)
    output.mkdir(mode=0o700)
    artifacts = pages('actions/runs/' + str(run_id) + '/artifacts', 'artifacts')
    finalized = finalized_artifact(artifacts, run)
    require(finalized is not None or not run.get('publication_finalized'),
            'missing original finalized publication artifact')
    if finalized is not None:
        # These bytes were verified and retained before the publisher started.
        # Do not reconstruct fresh manifests or choose a newer attestation.
        download_artifact(finalized, output, release_asset_names(tag) | FINALIZATION_ASSETS)
        m = publisher()
        m.validate_certified(output, tag, candidate, run_id)
        verify_files(output, tag, candidate)
        for path in [*output.glob('*.tar.gz'), *output.glob('*.zip'), output / 'release-manifest.json']:
            m.verify_attestation(path, run['head_sha'], tag)
        return
    allowed = release_asset_names(tag) - {'archive-provenance.jsonl'}
    for artifact in [select_artifact(artifacts, 'archives', run), certification_artifact(artifacts, run)]:
        download_artifact(artifact, output, allowed)
    # Certification can reuse successful E2E from an earlier attempt. The signed
    # report identifies those exact bytes; signature/coverage validation below
    # still runs before any original provenance or publication is accepted.
    report = json.loads((output / 'conformance-evidence.json').read_text())
    origin = report.get('origin', {})
    attempt = str(origin.get('run_attempt', ''))
    require(str(origin.get('run_id')) == str(run_id) and re.fullmatch(r'[1-9]\d*', attempt)
            and int(attempt) <= int(run['run_attempt']), 'certification E2E run/attempt mismatch')
    download_artifact(select_artifact(artifacts, 'provider-e2e-' + str(run_id) + '-' + attempt, run), output, allowed)
    m = publisher()
    m.validate_certified(output, tag, candidate, run_id)
    native = output / ('agent-workflow-' + tag[1:] + '-linux-amd64.tar.gz')
    (output / 'archive-provenance.jsonl').write_bytes(original_bundle(native, run))
    for path in [*output.glob('*.tar.gz'), *output.glob('*.zip')]:
        m.verify_attestation(path, run['head_sha'], tag)
    m.inventory(output, tag, candidate)
    (output / 'manifest-provenance.jsonl').write_bytes(original_bundle(output / 'release-manifest.json', run))
    m.verify_attestation(output / 'release-manifest.json', run['head_sha'], tag)
    m.checksums(output, tag)
    verify_files(output, tag, candidate)


def verify_files(output, tag, candidate):
    require({p.name for p in output.iterdir()} == release_asset_names(tag) | FINALIZATION_ASSETS,
            'recovery requires the complete original release asset set')
    subprocess.run(['python3', str(candidate / 'scripts/verify-release.py'), str(output)], check=True, cwd=candidate)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('phase', choices=['prepare', 'publish'])
    parser.add_argument('--tag', required=True)
    parser.add_argument('--run-id', required=True)
    parser.add_argument('--candidate', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    candidate, output = args.candidate.resolve(), args.output.resolve()
    if args.phase == 'prepare':
        prepare(args.tag, args.run_id, candidate, output)
    else:
        validate_origin(args.tag, args.run_id, candidate)
        verify_files(output, args.tag, candidate)
        publisher().publish(output, args.tag, candidate, args.run_id)
