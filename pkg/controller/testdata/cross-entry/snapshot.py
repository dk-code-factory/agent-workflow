"""Reproduce the pinned, inert CF package fixture from an existing Git checkout."""
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import zipfile

COMMIT = '574bab6acc6e23e0421b6544a43e37b4eeec4995'
PREFIX = 'cf_workflows/workflows/dk-pr-fix/'


def generate(checkout):
    destination = Path(__file__).resolve().parent
    git = ['git', '-C', str(checkout)]
    files = {}
    listing = subprocess.check_output(git + ['ls-tree', '-r', COMMIT, PREFIX], text=True)
    with zipfile.ZipFile(destination / 'cf-package.zip', 'w', zipfile.ZIP_DEFLATED,
                         compresslevel=9) as archive:
        for line in listing.splitlines():
            metadata, name = line.split('\t')
            mode, kind, oid = metadata.split()
            if kind != 'blob' or mode not in ('100644', '100755') or not name.startswith(PREFIX):
                raise ValueError('unexpected source member')
            name = name.removeprefix(PREFIX)
            raw = subprocess.check_output(git + ['cat-file', 'blob', oid])
            info = zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = int(mode, 8) << 16
            archive.writestr(info, raw)
            files[name] = {'sha256': hashlib.sha256(raw).hexdigest(),
                           'bytes': len(raw), 'mode': mode}
    digest = hashlib.sha256((destination / 'cf-package.zip').read_bytes()).hexdigest()
    manifest = {'repository': 'https://github.com/dk-code-factory/cf-workflows',
                'commit': COMMIT, 'source_directory': PREFIX,
                'archive_sha256': digest, 'files': files}
    (destination / 'manifest.json').write_text(json.dumps(manifest, indent=2) + '\n')
    (destination / 'LICENSE').write_bytes(
        subprocess.check_output(git + ['show', f'{COMMIT}:{PREFIX}LICENSE']))


if __name__ == '__main__':
    generate(Path(sys.argv[1]))
