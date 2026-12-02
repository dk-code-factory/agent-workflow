"""Product release asset policy shared by publication and offline verification."""

REQUIRED_AUDITS = frozenset({
    'provider-cli-vulnerabilities.json', 'go-vulnerabilities.json',
    'npm-vulnerabilities.json', 'codex-image-vulnerabilities.json',
})
FINALIZATION_ASSETS = frozenset({
    'release-manifest.json', 'manifest-provenance.jsonl', 'SHA256SUMS',
})


def release_asset_names(tag):
    version = tag.removeprefix('v')
    return {
        *{f'agent-workflow-{version}-{os}-{arch}.tar.gz'
          for os in ['linux', 'darwin'] for arch in ['amd64', 'arm64']},
        f'agent-workflow-plugin-{version}.zip',
        'dependencies.json', 'sbom.cdx.json',
        *REQUIRED_AUDITS,
        'vulnerability-summary.json', 'archive-provenance.jsonl',
        'conformance-evidence.json', 'conformance-evidence.json.asc',
        'automated-evidence.json',
    }
