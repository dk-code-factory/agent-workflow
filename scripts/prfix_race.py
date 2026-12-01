#!/usr/bin/env python3
"""Partition a complete Go package race suite across independent CI jobs."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
PACKAGE = './pkg/prfix'


def parse_tests(output):
    names = []
    for line in output.splitlines():
        if re.fullmatch(r'(?:Test|Example|Fuzz)\w*', line):
            names.append(line)
        elif line.startswith(('ok ', '? ')):
            continue
        elif line.strip():
            raise ValueError(f'Unexpected Go test discovery output: {line}')
    if not names or len(names) != len(set(names)):
        raise ValueError('Go test discovery must return nonempty unique names')
    return sorted(names)


def select_tests(names, shard, shards, durations=None):
    if shards < 1 or shard < 0 or shard >= shards or shards > len(names):
        raise ValueError('Every shard must have a valid index and at least one test')
    if not durations:
        return names[shard::shards]
    groups = [[] for _ in range(shards)]
    totals = [0.0] * shards
    # Longest-first scheduling limits the slowest job while preserving complete
    # discovery. New tests are included with a small positive fallback weight.
    for name in sorted(names, key=lambda name: (-durations.get(name, 1.0), name)):
        selected = min(range(shards), key=lambda index: (totals[index], index))
        groups[selected].append(name)
        totals[selected] += durations.get(name, 1.0)
    return sorted(groups[shard])


def load_durations(path, package):
    data = json.loads(path.read_text())
    packages = data['packages']
    if not isinstance(packages, dict) or package not in packages:
        raise ValueError('Race timing inventory must contain the selected package')
    durations = packages[package]
    if not isinstance(durations, dict) or any(
            not isinstance(name, str) or type(seconds) not in (int, float)
            or not math.isfinite(seconds) or seconds <= 0
            for name, seconds in durations.items()):
        raise ValueError('Race timings must be finite positive seconds by test name')
    return durations


def run_pattern(names):
    return '^(' + '|'.join(re.escape(name) for name in names) + ')$'


def run_selected(names, package=PACKAGE, report=None, cache=False):
    if cache and report is not None:
        raise ValueError('Timing reports require fresh test execution')
    timeout = '120m' if package == './pkg/workflows' else '60m'
    command = ['go', 'test', '-race', '-timeout', timeout, package,
               '-run', run_pattern(names)]
    if not cache:
        command.append('-count=1')
    if report is None:
        return subprocess.run(command, cwd=ROOT).returncode
    results = {}
    malformed = False
    with subprocess.Popen([*command, '-json'], cwd=ROOT, text=True,
                          stdout=subprocess.PIPE) as process:
        for line in process.stdout:
            try:
                event = json.loads(line)
            except ValueError:
                malformed = True
                print(line, end='', flush=True)
                continue
            print(event.get('Output', ''), end='', flush=True)
            name = event.get('Test', '')
            if name and '/' not in name and event.get('Action') in ('pass', 'skip', 'fail'):
                results[name] = {'action': event['Action'], 'elapsed': event['Elapsed']}
        status = process.wait()
    if status == 0 and (malformed or set(results) != set(names)
                        or any(result['action'] == 'fail' for result in results.values())):
        print('Race report does not account for every selected test', file=sys.stderr)
        status = 1
    path = Path(report)
    path.parent.mkdir(parents=True, exist_ok=True)
    report_data = {'package': package, 'selected': names,
                   'results': results, 'returncode': status}
    path.write_text(json.dumps(report_data, indent=2, sort_keys=True) + '\n')
    # Preserve the exact report when the artifact service is unavailable.
    print('RACE_TIMING_REPORT=' + json.dumps(report_data, sort_keys=True), flush=True)
    return status


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    selection = parser.add_mutually_exclusive_group(required=True)
    selection.add_argument('--shard', type=int)
    selection.add_argument('--all', action='store_true', help='Run all shards concurrently')
    parser.add_argument('--package', default=PACKAGE, choices=[PACKAGE, './pkg/workflows'])
    parser.add_argument('--shards', type=int, required=True)
    parser.add_argument('--list', action='store_true', help='Print selection without running it')
    parser.add_argument('--report', type=Path, help='Write top-level timings for one shard')
    parser.add_argument('--cache', action='store_true',
                        help='Allow Go to reuse successful local test results')
    args = parser.parse_args()
    if args.report is not None and (args.all or args.list):
        parser.error('--report requires an executing --shard selection')
    if args.report is not None and args.cache:
        parser.error('--report requires fresh test execution; omit --cache')
    # Warm the execution build during discovery. Listing runs no tests, so only
    # this process can omit the race runtime's exit wait.
    discovery_env = dict(os.environ, GORACE=os.environ.get('GORACE', '') + ' atexit_sleep_ms=0')
    discovered = subprocess.run(
        ['go', 'test', '-race', args.package, '-list', '^(Test|Example|Fuzz)'],
        cwd=ROOT, env=discovery_env, text=True, stdout=subprocess.PIPE, check=True)
    names = parse_tests(discovered.stdout)
    durations = load_durations(ROOT / 'scripts' / 'race-test-durations.json', args.package)
    if args.all:
        groups = [select_tests(names, shard, args.shards, durations) for shard in range(args.shards)]
        if not groups:
            parser.error('At least one shard is required')
        if args.list:
            print(json.dumps({'shards': groups, 'total': len(names)}), flush=True)
            return 0
        with ThreadPoolExecutor(max_workers=args.shards) as executor:
            results = list(executor.map(
                lambda group: run_selected(group, args.package, cache=args.cache), groups))
        return next((result for result in results if result != 0), 0)
    selected = select_tests(names, args.shard, args.shards, durations)
    print(json.dumps({'shard': args.shard, 'shards': args.shards,
                      'total': len(names), 'tests': selected}), flush=True)
    if args.list:
        return 0
    if args.report is not None:
        return run_selected(selected, args.package, args.report)
    return run_selected(selected, args.package, cache=args.cache)


if __name__ == '__main__':
    raise SystemExit(main())
