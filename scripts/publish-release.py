#!/usr/bin/env python3
"""Tag-CI publisher for CLI/plugin archives. Reuses matching drafts and never replaces assets.

Only invoked by release.yml after validate-release.py and deterministic CI pass.
"""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

from release_lib import ROOT, git, sha256, source_fingerprint
from release_assets import release_asset_names, FINALIZATION_ASSETS
from release_drafts import find_release

REPO = 'dk-code-factory/agent-workflow'
WORKFLOW = REPO + '/.github/workflows/release.yml'

def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)

def gh_json(*args):
    return json.loads(subprocess.check_output(['gh', *args], text=True))

def require(condition, message):
    if not condition:
        raise ValueError(message)

def release_files(out, tag, extra=()):
    allowed = release_asset_names(tag) | set(extra)
    files = sorted(out.iterdir())
    require(all(p.name in allowed and p.is_file() and not p.is_symlink() for p in files),
            'unexpected release output; CI fixture images are not release assets')
    return files

def validate_certified(out, tag, source_root=ROOT, recovery_run=None):
    environment = dict(os.environ)
    if recovery_run is None:
        require(os.environ.get('GITHUB_WORKFLOW_REF') == WORKFLOW + '@refs/tags/' + tag,
                'publication only accepts release.yml')
    else:
        from recover_release import validate_origin
        original = validate_origin(tag, recovery_run, source_root)
        environment.update(GITHUB_RUN_ID=str(original['id']), GITHUB_RUN_ATTEMPT=str(original['run_attempt']))
    run('python3', str(source_root / 'scripts/validate-release.py'), tag,
        '--report-file', str(out / 'conformance-evidence.json'),
        '--automated-evidence', str(out / 'automated-evidence.json'), cwd=source_root, env=environment)

def inventory(out, tag, source_root=ROOT):
    commit = git('rev-parse', 'HEAD', root=source_root)
    require(commit == git('rev-parse', 'refs/tags/' + tag + '^{commit}', root=source_root), 'checkout does not match release tag')
    paths = release_files(out, tag, ['release-manifest.json', 'SHA256SUMS'])
    files = {p.name: sha256(p) for p in paths if p.name not in ['release-manifest.json', 'SHA256SUMS']}
    report = {'repository': REPO, 'tag': tag, 'commit': commit, 'source_fingerprint': source_fingerprint(source_root), 'assets': files}
    (out / 'release-manifest.json').write_text(json.dumps(report, indent=2, sort_keys=True) + '\n')
    files['release-manifest.json'] = sha256(out / 'release-manifest.json')
    (out / 'SHA256SUMS').write_text(''.join(d + '  ' + n + '\n' for n, d in sorted(files.items())))

def checksums(out, tag):
    paths = release_files(out, tag, FINALIZATION_ASSETS)
    (out / 'SHA256SUMS').write_text(''.join(sha256(p) + '  ' + p.name + '\n' for p in paths if p.name != 'SHA256SUMS'))

def verify_attestation(path, commit, tag):
    run('gh', 'attestation', 'verify', str(path), '--repo', REPO,
        '--signer-workflow', WORKFLOW, '--source-digest', commit,
        '--source-ref', 'refs/tags/' + tag, '--signer-digest', commit,
        '--bundle', str(path.parent / ('manifest-provenance.jsonl' if path.name == 'release-manifest.json' else 'archive-provenance.jsonl')))

def compatible_draft(release, tag, commit, expected):
    require(release.get('draft') is True, 'published versions cannot be reused or repaired')
    require(release.get('tag_name') == tag and release.get('target_commitish') == commit, 'draft commit mismatch')
    names = [a['name'] for a in release['assets']]
    require(len(names) == len(set(names)) and set(names) <= set(expected), 'unexpected or duplicate draft assets')

def verify_published_release(tag, timeout=120):
    """Wait only for GitHub's asynchronous release attestation; never republish."""
    command = ['gh', 'release', 'verify', tag, '--repo', REPO]
    absent = re.compile(r'no attestations for tag ' + re.escape(tag) + r' \(sha(?:1|256):[0-9a-f]+\)')
    deadline = time.monotonic() + timeout
    while True:
        result = subprocess.run(command, text=True, capture_output=True,
                                timeout=max(0.001, deadline - time.monotonic()))
        if result.stdout:
            print(result.stdout, end='')
        if result.stderr:
            print(result.stderr, end='', file=sys.stderr)
        if result.returncode == 0:
            return
        # Parsing, duplicate attestations, signatures and digest failures stop
        # immediately. Only the observed not-yet-available response can wait.
        missing = absent.fullmatch(result.stderr.strip()) or result.stderr.strip() == (
            'no attestations found for release ' + tag + ' in ' + REPO.split('/')[1])
        remaining = deadline - time.monotonic()
        if not missing or remaining <= 0:
            result.check_returncode()
        time.sleep(min(5, remaining))

def publish(out, tag, source_root=ROOT, recovery_run=None):
    local = json.loads((out / 'release-manifest.json').read_text())
    commit = local['commit']
    require('registry' not in local and set(local['assets']) <= release_asset_names(tag),
            'manifest contains unsupported image or registry assets')
    release_files(out, tag, FINALIZATION_ASSETS)
    require(local['tag'] == tag and local['repository'] == REPO, 'manifest identity mismatch')
    require(commit == git('rev-parse', 'HEAD', root=source_root) and local['source_fingerprint'] == source_fingerprint(source_root), 'source changed')
    expected = dict(local['assets'], **{'release-manifest.json': sha256(out / 'release-manifest.json'), 'SHA256SUMS': sha256(out / 'SHA256SUMS'), 'manifest-provenance.jsonl': sha256(out / 'manifest-provenance.jsonl')})
    require({p.name for p in out.iterdir()} == set(expected), 'unmanifested output files')
    for name, digest in expected.items():
        require(Path(name).name == name and sha256(out / name) == digest, 'local asset mismatch: ' + name)
    # Recheck all gates immediately before external effects. No offline override.
    validate_certified(out, tag, source_root, recovery_run)
    for path in sorted([*out.glob('*.tar.gz'), *out.glob('*.zip')]):
        verify_attestation(path, commit, tag)
    verify_attestation(out / 'release-manifest.json', commit, tag)
    # The tag endpoint only returns published releases. Inventory drafts first;
    # an unreadable or ambiguous inventory never permits another creation.
    release = find_release(REPO, tag)
    if release is None:
        run('gh', 'release', 'create', tag, '--repo', REPO, '--draft', '--verify-tag', '--target', commit,
            '--title', tag, '--notes', 'Verified immutable release for commit ' + commit + '. See release-manifest.json for digests and support evidence.')
        release = find_release(REPO, tag)
        require(release is not None, 'created draft is not visible; reconcile before retrying')
    compatible_draft(release, tag, commit, expected)
    with tempfile.TemporaryDirectory(prefix='release-download-') as directory:
        downloaded = Path(directory)
        for asset in release['assets']:
            name = asset['name']
            with (downloaded / name).open('wb') as stream:
                run('gh', 'api', '-H', 'Accept: application/octet-stream', 'repos/' + REPO + '/releases/assets/' + str(asset['id']), stdout=stream)
            require(sha256(downloaded / name) == expected[name], 'existing draft asset conflict: ' + name)
        present = {a['name'] for a in release['assets']}
        for name in sorted(set(expected) - present):
            run('gh', 'release', 'upload', tag, str(out / name), '--repo', REPO)
        # Fetch every uploaded byte again before closing the draft.
        release = gh_json('api', 'repos/' + REPO + '/releases/' + str(release['id']))
        compatible_draft(release, tag, commit, expected)
        require({a['name'] for a in release['assets']} == set(expected), 'incomplete draft')
        for asset in release['assets']:
            path = downloaded / asset['name']
            with path.open('wb') as stream:
                run('gh', 'api', '-H', 'Accept: application/octet-stream', 'repos/' + REPO + '/releases/assets/' + str(asset['id']), stdout=stream)
            require(sha256(path) == expected[path.name], 'draft download checksum mismatch')
        for path in [*downloaded.glob('*.tar.gz'), *downloaded.glob('*.zip')]:
            verify_attestation(path, commit, tag)
        verify_attestation(downloaded / 'release-manifest.json', commit, tag)
    run('gh', 'release', 'edit', tag, '--repo', REPO, '--draft=false')
    verify_published_release(tag)
    for name in sorted(expected):
        run('gh', 'release', 'verify-asset', tag, str(out / name), '--repo', REPO)

if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('phase', choices=['inventory', 'checksums', 'publish'])
    parser.add_argument('tag')
    parser.add_argument('--output', default='dist')
    args = parser.parse_args()
    require(os.environ.get('GITHUB_ACTIONS') == 'true' and os.environ.get('GITHUB_REPOSITORY') == REPO
            and os.environ.get('GITHUB_REF') == 'refs/tags/' + args.tag
            and os.environ.get('GITHUB_EVENT_NAME') == 'push', 'publisher only accepts repository tag-push CI')
    require(args.tag == 'v' + json.loads((ROOT / 'release/policy.json').read_text())['version'], 'version mismatch')
    {'inventory': inventory, 'checksums': checksums, 'publish': publish}[args.phase](Path(args.output).resolve(), args.tag)
