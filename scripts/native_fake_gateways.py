"""Run the native local fake-gateway selection in bounded, isolated Go processes."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import re
import subprocess


PATTERN = ('TestSDK(Bridge|Broker|Conversation|Native)AgainstFakeGateway|'
           'TestSDKBrokerNativeStreamBoundaries|TestSDKManaged|'
           'TestManagedConversationNative|TestManagedPublicAgentTaskNativeContinuation|'
           'TestCodexAgainstFakeGateway|TestCodexSkillAgainstFakeGateway|'
           'TestSkill(SDK|ChildBridge)AgainstFakeGateway')
PACKAGES = ('./pkg/clirunner', './internal/engine')


def discover(package):
    result = subprocess.run(['go', 'test', package, '-list', PATTERN],
                            check=True, stdout=subprocess.PIPE, text=True)
    names = []
    for line in result.stdout.splitlines():
        if re.fullmatch(r'Test\w+', line):
            if line in names:
                raise ValueError(f'duplicate test in {package}: {line}')
            names.append(line)
        elif line and not line.startswith(('ok\t', 'ok  ', '?\t', '?   ')):
            raise ValueError(f'unexpected discovery output from {package}: {line}')
    if not names:
        raise ValueError(f'no fake-gateway tests discovered in {package}')
    return names


def commands(package, names, jobs):
    return [['go', 'test', package, '-run', '^(' + '|'.join(map(re.escape, group)) + ')$',
             '-count=1', '-timeout=10m']
            for index in range(min(jobs, len(names)))
            if (group := names[index::jobs])]


def run(jobs):
    # Discover every package before dispatch, so a compile/list failure cannot
    # silently remove coverage. Each selected top-level test runs exactly once.
    tasks = [command for package in PACKAGES
             for command in commands(package, discover(package), jobs)]
    with ThreadPoolExecutor(max_workers=jobs) as pool:
        results = list(pool.map(execute, tasks))
    return 1 if any(results) else 0


def execute(command):
    print('+ ' + ' '.join(command), flush=True)
    return subprocess.run(command).returncode


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--jobs', type=int, default=3)
    args = parser.parse_args()
    if args.jobs < 1:
        parser.error('--jobs must be positive')
    return run(args.jobs)


if __name__ == '__main__':
    raise SystemExit(main())
