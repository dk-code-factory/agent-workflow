#!/usr/bin/env python3
"""Prepare a reviewed timing inventory artifact without changing the checkout."""
import argparse
import json
from pathlib import Path
import shutil
import subprocess
import sys

PACKAGES = {'./pkg/prfix', './pkg/workflows', './pkg/clirunner'}


def propose(repository, reports, output, source_tree, run_url):
    repository, reports, output = (Path(path).resolve() for path in (repository, reports, output))
    paths = sorted(reports.rglob('race-timings.json'))
    observed = {json.loads(path.read_text())['package'] for path in paths}
    if observed != PACKAGES:
        raise ValueError('proposal requires reports for all three race packages')
    output.mkdir(parents=True)
    inventory = output / 'race-test-durations.json'
    shutil.copyfile(repository / 'scripts/race-test-durations.json', inventory)
    # The measured source owns discovery and complete-report validation. Its
    # validator also rejects local Go source changes and unsuccessful shards.
    subprocess.run([sys.executable, str(repository / 'scripts/refresh_test_timings.py'),
                    '--inventory', str(inventory), '--source-tree', source_tree,
                    '--run-url', run_url, *map(str, paths)], cwd=repository, check=True)
    proposal = {'source_tree': source_tree, 'run_url': run_url,
                'reports': len(paths), 'inventory': inventory.name}
    (output / 'proposal.json').write_text(json.dumps(proposal, indent=2) + '\n')
    return proposal


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--repository', required=True, type=Path)
    parser.add_argument('--reports', required=True, type=Path)
    parser.add_argument('--output', required=True, type=Path)
    parser.add_argument('--source-tree', required=True)
    parser.add_argument('--run-url', required=True)
    args = parser.parse_args()
    print(json.dumps(propose(args.repository.resolve(), args.reports.resolve(),
                             args.output.resolve(), args.source_tree, args.run_url)))


if __name__ == '__main__':
    main()
