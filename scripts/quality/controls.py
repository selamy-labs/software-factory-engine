#!/usr/bin/env python3
"""F8 adapters. Exit 0 = judged clean; 1 = finding; 11 = unjudged.

Tools are explicit absolute paths from the trusted build, never installed here.
No network database fallback. Mutation always operates on a disposable copy.
"""
import collections
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile


class Unjudged(Exception):
    pass


def require(ok, message):
    if not ok:
        raise Unjudged(message)


def pairs(items):
    out = {}
    for key, value in items:
        require(key not in out, "duplicate JSON key: " + key)
        out[key] = value
    return out


def parse(text):
    return json.loads(text, object_pairs_hook=pairs,
                      parse_constant=lambda x: (_ for _ in ()).throw(Unjudged(x)))


def read_json(path):
    return parse(path.read_text())


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def tool(path):
    p = Path(path)
    require(p.is_absolute() and p.is_file() and os.access(p, os.X_OK),
            "missing executable absolute tool path: " + path)
    return str(p.resolve())


def invoke(args, cwd, env=None, data=None, timeout=900):
    return subprocess.run(args, cwd=cwd, env=env, input=data,
                          capture_output=True, text=True, timeout=timeout)


def completed(p, what):
    require(p.returncode == 0 and not p.stderr.strip(),
            f"{what}: exit {p.returncode}; stderr={p.stderr[-2000:]}")


def go_files(root):
    # Repository inventory, not a caller-supplied list that can omit files.
    # Include tests and fixtures; only generated Go and non-source trees leave.
    result = []
    def walk_error(error):
        raise error
    for directory, dirs, names in os.walk(root, followlinks=False, onerror=walk_error):
        dirs[:] = sorted(d for d in dirs if d != '.git' and d != '.codegraph'
                         and d != 'vendor' and not (Path(directory) == root
                         and d in ('bazel-bin', 'bazel-out', 'bazel-testlogs', 'bazel-' + root.name)
                         and (root / d).is_symlink()))
        for d in dirs:
            require(not (Path(directory) / d).is_symlink(), "symlink source directory")
        for name in sorted(names):
            if not name.endswith('.go'):
                continue
            p = Path(directory) / name
            require(not p.is_symlink() and p.is_file(), "nonregular Go input: " + str(p))
            rel = p.relative_to(root).as_posix()
            require(not any(c in rel for c in '\n\r\x00:'), "unsupported dupl filename: " + repr(rel))
            text = p.read_text()
            preamble = re.split(r'(?m)^package\s', text, maxsplit=1)[0]
            if re.search(r'^// Code generated .* DO NOT EDIT\.$', preamble, re.M):
                continue
            result.append(rel)
    require(result, "zero non-generated Go files scanned")
    return sorted(result)


def duplication(args):
    require(len(args) == 2, "usage: duplication.sh ABS_DUPL ROOT")
    scanner, root = tool(args[0]), Path(args[1]).resolve(strict=True)
    require(root.is_dir(), "root is not a directory")
    files = go_files(root)
    # Snapshot every selected file: one immutable population for this invocation.
    with tempfile.TemporaryDirectory(prefix='factory-dupl-') as tmp:
        snap = Path(tmp)
        for rel in files:
            out = snap / rel
            out.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(root / rel, out)
        p = invoke([scanner, '-files', '-t', '100'], snap, data=''.join(f+'\n' for f in files))
        completed(p, 'dupl')  # dupl logs parse errors but may exit zero.
        lines = p.stdout.strip().splitlines()
        require(lines and re.fullmatch(r'Found total [0-9]+ clone groups\.', lines[-1]),
                'missing/malformed dupl terminal summary')
        groups = int(lines[-1].split()[2])
        remaining, seen = 0, 0
        for line in lines[:-1]:
            if not line:
                continue
            match = re.fullmatch(r'found ([0-9]+) clones:', line)
            if match:
                require(remaining == 0 and int(match[1]) >= 2, 'invalid clone group')
                remaining, seen = int(match[1]), seen + 1
                continue
            match = re.fullmatch(r'  (.+):([0-9]+),([0-9]+)', line)
            require(match and remaining > 0 and match[1] in files
                    and 0 < int(match[2]) <= int(match[3]), 'unrecognized dupl output')
            remaining -= 1
        require(seen == groups and remaining == 0, 'incomplete dupl groups')
        print(p.stdout, end='')
        print(f'duplication: files={len(files)} threshold=100 groups={groups} tool_sha256={digest(Path(scanner))}')
        return int(groups > 0)


def stamp(value):
    require(isinstance(value, str), 'missing database timestamp')
    t = dt.datetime.fromisoformat(value.replace('Z', '+00:00'))
    require(t.tzinfo is not None, 'database timestamp lacks timezone')
    return t


def database(root, max_age):
    require(root.is_dir(), 'missing offline vulnerability database')
    meta = read_json(root / 'index/db.json')
    modified = stamp(meta.get('modified'))
    age = (dt.datetime.now(dt.timezone.utc) - modified).total_seconds()
    require(-300 <= age <= max_age * 3600, 'database stale or future-dated')
    modules = read_json(root / 'index/modules.json')
    vulns = read_json(root / 'index/vulns.json')
    require(isinstance(modules, list) and modules and isinstance(vulns, list) and vulns,
            'empty database index')
    entries = {}
    for v in vulns:
        ident = v.get('id', '')
        require(re.fullmatch(r'GO-[0-9]{4}-[0-9]+', ident) and ident not in entries,
                'invalid/duplicate advisory ID')
        require(stamp(v.get('modified')) <= modified, 'advisory newer than database')
        entry = read_json(root / 'ID' / (ident + '.json'))
        require(entry.get('id') == ident and entry.get('affected')
                and entry.get('database_specific', {}).get('url')
                and entry.get('modified') == v['modified'], 'incomplete advisory: ' + ident)
        entries[ident] = entry
    paths, referenced = set(), set()
    for m in modules:
        name = m.get('path')
        require(isinstance(name, str) and name and name not in paths and m.get('vulns'),
                'invalid/empty/duplicate module row')
        paths.add(name)
        for v in m['vulns']:
            ident = v.get('id')
            require(ident in entries and v.get('modified') == entries[ident]['modified'],
                    'dangling module advisory')
            require(any(a.get('package', {}).get('name') == name
                        for a in entries[ident]['affected']), 'module/advisory mismatch')
            referenced.add(ident)
    require(referenced == set(entries), 'unindexed advisory')
    # Bind the exact decompressed snapshot. No gz-only snapshot is accepted.
    h = hashlib.sha256()
    for rel in ['index/db.json', 'index/modules.json', 'index/vulns.json'] + [
            'ID/' + k + '.json' for k in sorted(entries)]:
        h.update(rel.encode() + b'\0' + (root / rel).read_bytes() + b'\0')
    return h.hexdigest()


def offline_env(config, go=None):
    env = dict(os.environ)
    for key in list(env):
        if key.startswith('GREMLINS_'):
            del env[key]
    env.update(GOPROXY='off', GOSUMDB='off', GOTOOLCHAIN='local', GOWORK='off',
               GOFLAGS='-mod=readonly', GOTELEMETRY='off', XDG_CONFIG_HOME=str(config))
    mode = config / 'go/telemetry/mode'
    mode.parent.mkdir(parents=True, exist_ok=True)
    mode.write_text('off\n')
    if go:
        env['PATH'] = str(Path(go).parent) + os.pathsep + env.get('PATH', '')
    return env


def vulncheck(args):
    require(len(args) >= 4, 'usage: vulncheck.sh ABS_GOVULNCHECK DB_DIR MAX_AGE_HOURS BINARY...')
    scanner, source = tool(args[0]), Path(args[1]).resolve(strict=True)
    age = int(args[2])
    require(0 < age <= 168, 'maximum database age must be 1..168 hours')
    binaries = [Path(x).resolve(strict=True) for x in args[3:]]
    require(all(p.is_file() and p.stat().st_size for p in binaries), 'missing/empty binary')
    with tempfile.TemporaryDirectory(prefix='factory-vuln-') as tmp:
        work = Path(tmp)
        # Avoid changes to the database after the preflight check.
        shutil.copytree(source, work / 'db', symlinks=False)
        db = work / 'db'
        db_hash = database(db, age)
        env = offline_env(work / 'config')
        url = db.as_uri()
        version = invoke([scanner, '-version', '-db', url], work, env)
        completed(version, 'govulncheck version')
        require('Scanner: govulncheck@v1.9.0' in version.stdout.splitlines(),
                'govulncheck must be pinned v1.9.0')
        found = False
        for index, binary in enumerate(binaries):
            snap = work / ('binary-' + str(index))
            shutil.copyfile(binary, snap)
            p = invoke([scanner, '-mode=binary', '-scan=symbol', '-db', url, str(snap)], work, env)
            require(not p.stderr.strip() and p.returncode in (0, 3),
                    f'govulncheck error exit={p.returncode} stderr={p.stderr[-2000:]}')
            require(p.stdout.strip(), 'empty scanner output')
            clean = p.stdout.strip().endswith('No vulnerabilities found.')
            hits = re.findall(r'^Vulnerability #[0-9]+: (GO-[0-9]{4}-[0-9]+)\s*$', p.stdout, re.M)
            if p.returncode == 0:
                require(clean and not hits, 'missing/contradictory clean completion')
            else:
                require(hits and not clean, 'exit 3 without vulnerability evidence')
                found = True
            print(p.stdout, end='')
            print(f'vulncheck: binary={binary} sha256={digest(snap)} db_sha256={db_hash} '
                  f'scanner=v1.9.0 tool_sha256={digest(Path(scanner))} symbol_findings={len(hits)}')
        return int(found)


TARGETS = ('internal/intake', 'internal/budget', 'internal/policy')
MIN_FLOOR = 80


def copy_source(root, destination):
    def ignore(directory, names):
        if Path(directory) != root:
            return []
        return [n for n in names if n in ('.git', '.codegraph') or
                n in ('bazel-bin', 'bazel-out', 'bazel-testlogs', 'bazel-' + root.name)
                and (root / n).is_symlink()]
    shutil.copytree(root, destination, ignore=ignore)


def mutation_score(report, target, root, floor):
    require(isinstance(report, dict) and report.get('files'), 'empty mutation report')
    counts, ids = collections.Counter(), set()
    for file in report['files']:
        name = Path(file['file_name'])
        relative = name.relative_to(root) if name.is_absolute() else Path(target) / name
        require(relative.parts[:len(Path(target).parts)] == Path(target).parts
                and '..' not in relative.parts and (root / relative).is_file(),
                'mutation outside selected scope: ' + str(name))
        for m in file['mutations']:
            key = (str(relative), m['line'], m['column'], m['type'])
            require(key not in ids and type(m['line']) is int and m['line'] > 0
                    and type(m['column']) is int and m['column'] > 0, 'invalid/duplicate mutant')
            ids.add(key)
            require(m['status'] in ('KILLED', 'LIVED', 'NOT COVERED', 'NOT VIABLE', 'TIMED OUT'),
                    'unfinished/skipped/unknown mutant')
            counts[m['status']] += 1
    require(ids, 'zero eligible mutants')
    # Timeouts/invalids are infrastructure uncertainty, never killed mutants.
    require(not counts['TIMED OUT'] and not counts['NOT VIABLE'],
            'timed out or nonviable mutants require investigation')
    for field, status in [('mutants_killed', 'KILLED'), ('mutants_lived', 'LIVED'),
                          ('mutants_not_covered', 'NOT COVERED'), ('mutants_not_viable', 'NOT VIABLE')]:
        require(type(report.get(field)) is int and report[field] == counts[status],
                'mutation count mismatch: ' + field)
    require(report.get('mutants_total') == counts['KILLED'] + counts['LIVED'],
            'Gremlins total inconsistent with covered population')
    total = counts['KILLED'] + counts['LIVED'] + counts['NOT COVERED']
    require(total > 0, 'zero mutation denominator')
    score = 100 * counts['KILLED'] / total
    print(f'mutation: {target} counts={dict(counts)} score={score:.2f} floor={floor}')
    return 100 * counts['KILLED'] >= floor * total


def mutation(args):
    require(len(args) == 4, 'usage: mutation.sh ABS_GREMLINS ABS_PINNED_GO ROOT FLOOR')
    scanner, go = tool(args[0]), tool(args[1])
    root, floor = Path(args[2]).resolve(strict=True), int(args[3])
    require(MIN_FLOOR <= floor <= 100, 'mutation floor must be 80..100 (never lower existing ratchet)')
    for target in TARGETS:
        require((root / target).is_dir(), 'missing mandatory mutation target: ' + target)
        go_files(root / target)
    v = invoke([scanner, '--version'], root)
    completed(v, 'Gremlins version')
    require(re.fullmatch(r'gremlins version v0\.6\.0 \S+\s*', v.stdout), 'require Gremlins v0.6.0')
    with tempfile.TemporaryDirectory(prefix='factory-mutation-') as tmp:
        work = Path(tmp)
        snapshot = work / 'source'
        copy_source(root, snapshot)
        env = offline_env(work / 'config', go)
        env['TMPDIR'] = str(work)
        env['GOMAXPROCS'] = '1'
        driver = work / 'bin/go'
        driver.parent.mkdir()
        shutil.copyfile(Path(__file__).with_name('go_test_driver.py'), driver)
        driver.chmod(0o700)
        env['PATH'] = str(driver.parent) + os.pathsep + env['PATH']
        env['FACTORY_QUALITY_GO'] = go
        test_log = work / 'test-invocations.jsonl'
        env['FACTORY_QUALITY_TEST_LOG'] = str(test_log)
        config = work / 'gremlins.yml'
        config.write_text('{}\n')
        pristine = invoke([go, 'test', '-count=1', '-timeout=120s', '-json'] +
                          ['./' + t for t in TARGETS], snapshot, env)
        completed(pristine, 'pristine tests')
        events = [parse(line) for line in pristine.stdout.splitlines() if line]
        for target in TARGETS:
            require(any(e.get('Action') == 'pass' and e.get('Test')
                        and e.get('Package', '').endswith('/' + target) for e in events),
                    'no passing tests for ' + target)
        passed = True
        for index, target in enumerate(TARGETS):
            test_log.write_text('')
            out = work / ('mutants-' + str(index) + '.json')
            # Gremlins 0.6.0 emits "-cpu 1" as ONE argv entry when test-cpu=1;
            # go test exits 1, which Gremlins mislabels KILLED. Keep it zero.
            cmd = [scanner, '--config', str(config), 'unleash', '--workers=1', '--test-cpu=0',
                   '--dry-run=false', '--threshold-efficacy=0', '--threshold-mcover=0',
                   '--output', str(out), str(snapshot / target)]
            p = invoke(cmd, snapshot, env, timeout=3600)
            # Go prints this informational line for a dependency-free module.
            # Everything else on stderr remains an error.
            p.stderr = ''.join(line for line in p.stderr.splitlines(keepends=True)
                               if line.rstrip() != 'go: no module dependencies to download')
            completed(p, 'Gremlins')
            require(out.is_file() and out.stat().st_size, 'missing fresh mutation report')
            report = read_json(out)
            calls = [parse(line) for line in test_log.read_text().splitlines()]
            require(calls and all(c['outcome'] in ('pass', 'killed') for c in calls),
                    'mutation test CLI/build/infrastructure failure')
            require(sum(c['outcome'] == 'killed' for c in calls) == report.get('mutants_killed'),
                    'Gremlins kill count lacks matching Go test failure evidence')
            # Preserve every survivor and its site in the CI log.
            print(json.dumps(report, sort_keys=True))
            passed = mutation_score(report, target, snapshot, floor) and passed
        print(f'mutation: tool_sha256={digest(Path(scanner))} go_sha256={digest(Path(go))}')
        return int(not passed)


def main():
    try:
        require(len(sys.argv) > 1, 'missing control name')
        fn = {'duplication': duplication, 'vulncheck': vulncheck, 'mutation': mutation}.get(sys.argv[1])
        require(fn is not None, 'unknown control')
        return fn(sys.argv[2:])
    except (Unjudged, OSError, ValueError, KeyError, TypeError, AttributeError,
            subprocess.TimeoutExpired) as exc:
        print('UNJUDGED: ' + str(exc), file=sys.stderr)
        return 11


if __name__ == '__main__':
    sys.exit(main())
