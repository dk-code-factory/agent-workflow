#!/usr/bin/env python3
"""Refresh shard weights from complete, successful Linux CI reports."""
import argparse
import json
import math
import os
from pathlib import Path
import re
import subprocess
import tempfile

PACKAGES = ('./pkg/prfix', './pkg/workflows', './pkg/clirunner')
MINIMUM_SECONDS = 0.01


def refreshed_inventory(inventory, reports, discovered, source_tree, run_url):
    """Validate every report before replacing any inventory entries."""
    result = json.loads(json.dumps(inventory))
    grouped = {}
    platforms = {}
    for report in reports:
        package = report['package']
        if package not in PACKAGES or report['returncode'] != 0:
            raise ValueError('unsupported package or unsuccessful report')
        platform = report.get('platform')
        if platform not in ('linux/amd64', 'linux/arm64'):
            raise ValueError('report must identify its measured Linux architecture')
        selected = report['selected']
        if not selected or len(set(selected)) != len(selected) or set(selected) != set(report['results']):
            raise ValueError('report must account for every selected test exactly once')
        tests = grouped.setdefault(package, {})
        measured_platforms = platforms.setdefault(package, {})
        for name in selected:
            event = report['results'][name]
            elapsed = event['elapsed']
            if name in tests or event['action'] not in ('pass', 'skip'):
                raise ValueError('duplicate test or unsuccessful result: ' + name)
            if isinstance(elapsed, bool) or not isinstance(elapsed, (int, float)) or not math.isfinite(elapsed) or elapsed < 0:
                raise ValueError('invalid elapsed time: ' + name)
            tests[name] = event
            measured_platforms[name] = platform
    if not grouped:
        raise ValueError('no timing reports')
    for package, tests in grouped.items():
        if set(tests) != set(discovered[package]):
            raise ValueError('reports do not cover current discovery for ' + package)
        # A skip is not a passing runtime measurement. Unmeasured tests retain
        # the runner's fallback weight until a future report actually runs them.
        weights = {name: max(MINIMUM_SECONDS, event['elapsed'])
                   for name, event in tests.items() if event['action'] == 'pass'}
        result['packages'][package] = dict(sorted(weights.items()))
        result.setdefault('sources', {})[package] = {
            'source_tree': source_tree, 'run_url': run_url,
            'platform': max(sorted(set(platforms[package].values())),
                            key=lambda value: list(platforms[package].values()).count(value)),
            'discovered': len(tests),
            'passed': sum(event['action'] == 'pass' for event in tests.values()),
            'skipped': sorted(name for name, event in tests.items() if event['action'] == 'skip'),
            'minimum_seconds': MINIMUM_SECONDS,
        }
        source = result['sources'][package]
        overrides = {name: platform for name, platform in sorted(platforms[package].items())
                     if platform != source['platform']}
        if overrides:
            source['platform_overrides'] = overrides
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('reports', nargs='+', type=Path)
    parser.add_argument('--source-tree', required=True)
    parser.add_argument('--run-url', required=True)
    parser.add_argument('--inventory', type=Path, default=Path(__file__).with_name('race-test-durations.json'))
    args = parser.parse_args()
    if not re.fullmatch('[0-9a-f]{40}', args.source_tree):
        parser.error('--source-tree must be the full measured commit SHA')
    if not re.fullmatch(r'https://github.com/dk-code-factory/agent-workflow/actions/runs/[0-9]+', args.run_url):
        parser.error('--run-url must identify the measured repository CI run')
    root = Path(__file__).resolve().parents[1]
    reports = [json.loads(path.read_text()) for path in args.reports]
    packages = sorted({report['package'] for report in reports})
    if any(package not in PACKAGES for package in packages):
        parser.error('unsupported report package')
    # Refresh only against the measured Go sources, including local edits. The
    # inventory and documentation may change while those sources stay pinned.
    subprocess.run(['git', 'diff', '--exit-code', args.source_tree, '--',
                    'go.mod', 'go.sum', 'pkg', 'internal', 'cmd', 'examples'], cwd=root, check=True)
    discovered = {}
    env = dict(os.environ, GORACE=os.environ.get('GORACE', '') + ' atexit_sleep_ms=0')
    for package in packages:
        output = subprocess.check_output(['go', 'test', '-race', package, '-list', '^(Test|Example|Fuzz)'],
                                         cwd=root, env=env, text=True)
        discovered[package] = [line for line in output.splitlines()
                               if re.fullmatch(r'(Test|Example|Fuzz)\w*', line)]
    result = refreshed_inventory(json.loads(args.inventory.read_text()), reports, discovered,
                                 args.source_tree, args.run_url)
    # A failed validation leaves the checked-in inventory untouched.
    with tempfile.NamedTemporaryFile(mode='w', dir=args.inventory.parent, delete=False) as stream:
        temporary = Path(stream.name)
        try:
            stream.write(json.dumps(result, indent=2) + '\n')
            stream.close()
            temporary.replace(args.inventory)
        finally:
            temporary.unlink(missing_ok=True)
    print('Refreshed ' + ', '.join(packages))


if __name__ == '__main__':
    main()
