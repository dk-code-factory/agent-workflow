"""Regenerate/check the exact pinned CF interpreter excerpt without dependencies."""
import argparse
import ast
import hashlib
from pathlib import Path

SOURCE_SHA256 = "1be478126a9896d35da5e3f1261a5a75ea44badfc5a7d7b2a1b8542c2daf01fd"
EXCERPT_SHA256 = '563a2e6748faa47808044e56714d1dd4a59b2051a12f4f491d7ee3073a9a6ff9'
HEADER = '# MIT; copied from cf-workflows skill_installation.py at\n# 574bab6acc6e23e0421b6544a43e37b4eeec4995. See ../cross-entry/LICENSE.\n# Only the existing declarative recipe interpreter is retained here; graph\n# topology comes from the original captured skill-specialization.yaml.\nimport copy\nimport json\nimport re\nimport sys\n\n'
FOOTER = "data = json.load(sys.stdin)\nvalues = data['values']\nvalues['forwarding'] = data['recipe']['forwarding']\nchanged = _materialize(data['documents'], data['recipe']['operations'], values)\nrole = _literal(data['recipe']['role'], data['role_values'])\njson.dump({'documents': {name: data['documents'][name] for name in sorted(changed)}, 'role': role}, sys.stdout, sort_keys=True)\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source', type=Path, help='exact pinned skill_installation.py')
    parser.add_argument('--check', action='store_true')
    args = parser.parse_args()
    target = Path(__file__).with_name('materialize.py')
    current = target.read_text()
    if args.source:
        raw = args.source.read_bytes()
        if hashlib.sha256(raw).hexdigest() != SOURCE_SHA256:
            parser.error('source differs from pinned complete CF file')
        text = raw.decode()
        nodes = ast.parse(text).body
        first = next(n for n in nodes if isinstance(n, ast.FunctionDef) and n.name == '_lookup')
        after = next(n for n in nodes if isinstance(n, ast.FunctionDef) and n.name == '_manifest')
        excerpt = ''.join(text.splitlines(keepends=True)[first.lineno-1:after.lineno-1])
    else:
        if not current.startswith(HEADER) or not current.endswith(FOOTER):
            parser.error('fixture wrapper differs from reproducible wrapper')
        excerpt = current[len(HEADER):-len(FOOTER)]
    if hashlib.sha256(excerpt.encode()).hexdigest() != EXCERPT_SHA256:
        parser.error('interpreter excerpt differs from pinned original bytes')
    expected = HEADER + excerpt + FOOTER
    if args.check:
        if current != expected:
            parser.error('materialize.py requires regeneration')
    elif args.source:
        target.write_text(expected)
    else:
        parser.error('regeneration requires --source; use --check for offline verification')


if __name__ == '__main__':
    main()
