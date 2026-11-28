#!/usr/bin/env python3
"""Gremlins Go driver: infrastructure/build/CLI failure is never a kill."""
import json
import os
from pathlib import Path
import subprocess
import sys


def main():
    args = sys.argv[1:]
    command = [os.environ['FACTORY_QUALITY_GO']] + args
    if not args or args[0] != 'test':
        return subprocess.call(command)
    command = [command[0], 'test', '-json', '-count=1'] + args[1:]
    p = subprocess.run(command, capture_output=True, text=True)
    sys.stdout.write(p.stdout)
    sys.stderr.write(p.stderr)
    try:
        events = [json.loads(line) for line in p.stdout.splitlines() if line]
        test_failed = any(e.get('Action') == 'fail' and e.get('Test') for e in events)
        pkg_failed = any(e.get('Action') == 'fail' and not e.get('Test') for e in events)
        test_passed = any(e.get('Action') == 'pass' and e.get('Test') for e in events)
        build_failed = any(e.get('Action') == 'build-fail' or e.get('FailedBuild') for e in events)
        clean = p.returncode == 0 and test_passed and not pkg_failed and not build_failed
        killed = p.returncode == 1 and test_failed and pkg_failed and not build_failed
    except (ValueError, TypeError, AttributeError):
        clean = killed = False
    outcome = 'pass' if clean else 'killed' if killed else 'unjudged'
    with Path(os.environ['FACTORY_QUALITY_TEST_LOG']).open('a') as log:
        log.write(json.dumps({'outcome': outcome, 'cwd': os.getcwd(), 'argv': args,
                              'exit': p.returncode}) + '\n')
    if outcome == 'unjudged':
        return 2
    return p.returncode


if __name__ == '__main__':
    sys.exit(main())
