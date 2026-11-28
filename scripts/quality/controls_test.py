#!/usr/bin/env python3
"""Real-tool planted defects plus adapter fault injection; no external services.

Run: python3 controls_test.py ABS_DUPL ABS_GOVULNCHECK ABS_GREMLINS ABS_PINNED_GO
"""
import datetime as dt
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

TOOLS = [str(Path(x).resolve()) for x in sys.argv[1:]]
sys.argv[1:] = []
HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location('controls', HERE / 'controls.py')
controls = importlib.util.module_from_spec(spec)
spec.loader.exec_module(controls)


class Controls(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='factory-f8-witness-')
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.env = controls.offline_env(self.root / 'config', TOOLS[3])

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
        return path

    def run_gate(self, name, args, want):
        p = subprocess.run(['bash', str(HERE / (name + '.sh'))] + list(map(str, args)),
                           env=self.env, capture_output=True, text=True, timeout=240)
        self.assertEqual(p.returncode, want, p.stdout + p.stderr)
        return p.stdout + p.stderr

    def fake(self, name, body):
        p = self.write(name, '#!/usr/bin/env python3\n' + body)
        p.chmod(0o700)
        return p

    def test_duplication_clean_and_cloned_code(self):
        root = self.root / 'src'
        body = 'package p\nfunc A(x int) int {\n' + ''.join(
            f'if x > {n} {{ x += {n} }}\n' for n in range(25)) + 'return x\n}\n'
        self.write('src/a.go', body)
        # A short clean file cannot accidentally contain internal >100-node clones.
        self.write('src/a.go', 'package p\nfunc A(x int) int { return x + 1 }\n')
        self.run_gate('duplication', [TOOLS[0], root], 0)
        self.write('src/a.go', body)
        self.write('src/b.go', body.replace('func A', 'func B'))
        self.run_gate('duplication', [TOOLS[0], root], 1)

    def test_duplication_empty_generated_invalid_names_and_parser(self):
        root = self.root / 'src'
        root.mkdir()
        self.run_gate('duplication', [TOOLS[0], root], 11)
        p = self.write('src/generated.go', '// Code generated witness. DO NOT EDIT.\npackage p\n')
        self.run_gate('duplication', [TOOLS[0], root], 11)
        p.unlink()
        bad = self.write('src/bad.go', 'package p\nfunc broken( {\n')
        self.run_gate('duplication', [TOOLS[0], root], 11)
        bad.unlink()
        odd = self.write('src/new\nline.go', 'package p\n')
        self.run_gate('duplication', [TOOLS[0], root], 11)
        odd.unlink()
        self.write('src/good.go', 'package p\n')
        (root / 'broken.go').symlink_to(root / 'missing.go')
        self.run_gate('duplication', [TOOLS[0], root], 11)

    def test_duplication_scanner_faults(self):
        self.write('src/a.go', 'package p\n')
        for name, body in [('empty', ''), ('malformed', 'print("unexpected")\n'),
                           ('error', 'import sys\nsys.exit(2)\n'),
                           ('stderr', 'import sys\nprint("parse error",file=sys.stderr)\nprint("\\nFound total 0 clone groups.")\n')]:
            with self.subTest(name=name):
                self.run_gate('duplication', [self.fake(name, body), self.root / 'src'], 11)

    def test_inventory_cannot_silently_skip_a_subtree(self):
        self.write('src/a.go', 'package p\n')
        hidden = self.write('src/internal/bazel-helper/b.go', 'package p\n')
        self.assertIn('internal/bazel-helper/b.go', controls.go_files(self.root / 'src'))
        original = os.scandir
        def scandir(path):
            if Path(path) == hidden.parent:
                raise PermissionError('planted unreadable subtree')
            return original(path)
        with mock.patch.object(controls.os, 'scandir', side_effect=scandir):
            with self.assertRaises(PermissionError):
                controls.go_files(self.root / 'src')

    def binary(self):
        self.write('program/go.mod', 'module example.invalid/f8-witness\n\ngo 1.26\n')
        self.write('program/main.go', 'package main\nimport "fmt"\nfunc main(){fmt.Println("witness")}\n')
        binary = self.root / 'program.bin'
        p = subprocess.run([TOOLS[3], 'build', '-o', str(binary), '.'],
                           cwd=self.root / 'program', env=self.env, capture_output=True, text=True)
        self.assertEqual(p.returncode, 0, p.stderr)
        return binary

    def db(self, fixed=False):
        stamp = dt.datetime.now(dt.timezone.utc).replace(microsecond=0).isoformat().replace('+00:00', 'Z')
        ident = 'GO-2026-99999'
        events = [{'introduced': '0'}] + ([{'fixed': '1.0.0'}] if fixed else [])
        values = {
            'index/db.json': {'modified': stamp},
            'index/modules.json': [{'path': 'stdlib', 'vulns': [{'id': ident, 'modified': stamp}]}],
            'index/vulns.json': [{'id': ident, 'modified': stamp, 'aliases': []}],
            'ID/' + ident + '.json': {'schema_version': '1.3.1', 'id': ident,
                'modified': stamp, 'published': stamp, 'summary': 'Planted F8 advisory',
                'details': 'Synthetic local witness, not a real vulnerability.',
                'database_specific': {'url': 'https://example.invalid/GO-2026-99999'},
                'affected': [{'package': {'name': 'stdlib', 'ecosystem': 'Go'},
                    'ranges': [{'type': 'SEMVER', 'events': events}],
                    'ecosystem_specific': {'imports': [{'path': 'fmt', 'symbols': ['Println']}]}}]},
        }
        for path, value in values.items():
            self.write('db/' + path, json.dumps(value))
        return self.root / 'db'

    def test_vulnerability_real_clean_and_planted_advisory(self):
        binary = self.binary()
        self.run_gate('vulncheck', [TOOLS[1], self.db(True), 168, binary], 0)
        self.run_gate('vulncheck', [TOOLS[1], self.db(False), 168, binary], 1)

    def test_vulnerability_empty_null_dangling_stale_databases(self):
        binary = self.binary()
        db = self.db(True)
        for value in ('[]', 'null', '[null]'):
            self.write('db/index/modules.json', value)
            self.run_gate('vulncheck', [TOOLS[1], db, 168, binary], 11)
        self.db(True)
        (db / 'ID/GO-2026-99999.json').unlink()
        self.run_gate('vulncheck', [TOOLS[1], db, 168, binary], 11)
        self.db(True)
        self.write('db/index/db.json', '{"modified":"2000-01-01T00:00:00Z"}')
        self.run_gate('vulncheck', [TOOLS[1], db, 168, binary], 11)

    def test_vulnerability_scanner_faults(self):
        binary, db = self.binary(), self.db(True)
        preamble = 'import sys\nif "-version" in sys.argv:\n print("Scanner: govulncheck@v1.9.0")\n sys.exit(0)\n'
        for name, body in [('empty', ''), ('truncated', 'print("Scanning your binary...")\n'),
                           ('garbage', 'print("all good")\n'), ('error', 'sys.exit(2)\n'),
                           ('fakefinding', 'print("No vulnerabilities found.")\nsys.exit(3)\n')]:
            with self.subTest(name=name):
                self.run_gate('vulncheck', [self.fake(name, preamble + body), db, 168, binary], 11)
        wrong = self.fake('wrong', 'print("Scanner: govulncheck@v1.8.0")\n')
        self.run_gate('vulncheck', [wrong, db, 168, binary], 11)

    def module(self, weak=False):
        self.write('module/go.mod', 'module example.invalid/f8-mutation\n\ngo 1.26\n')
        for target in controls.TARGETS:
            package = Path(target).name
            self.write('module/' + target + '/gate.go',
                       'package ' + package + '\nfunc Allowed(n int) bool { return n < 10 }\n')
            check = 'if Allowed(10) {t.Fatal("boundary accepted")}' if not weak else ''
            self.write('module/' + target + '/gate_test.go',
                       'package ' + package + '\nimport "testing"\n'
                       'func TestAllowed(t *testing.T){if !Allowed(9){t.Fatal("valid refused")};' + check + '}\n')
        return self.root / 'module'

    def test_mutation_real_kill_and_survivor_rejection(self):
        root = self.module()
        self.run_gate('mutation', [TOOLS[2], TOOLS[3], root, 80], 0)
        self.module(weak=True)
        output = self.run_gate('mutation', [TOOLS[2], TOOLS[3], root, 80], 1)
        self.assertIn('LIVED', output)

    def test_mutation_planted_boundary_defect_fails_pristine(self):
        root = self.module()
        p = root / 'internal/budget/gate.go'
        p.write_text(p.read_text().replace('n < 10', 'n <= 10'))
        output = self.run_gate('mutation', [TOOLS[2], TOOLS[3], root, 80], 11)
        self.assertIn('pristine', output)

    def test_mutation_missing_target_empty_report_and_floor(self):
        root = self.module()
        self.run_gate('mutation', [TOOLS[2], TOOLS[3], root, 79], 11)
        fake = self.fake('empty-gremlins', 'import sys\nif "--version" in sys.argv: print("gremlins version v0.6.0 linux/amd64")\n')
        self.run_gate('mutation', [fake, TOOLS[3], root, 80], 11)
        shutil.rmtree(root / 'internal/policy')
        self.run_gate('mutation', [TOOLS[2], TOOLS[3], root, 80], 11)

    def test_mutation_report_population_and_status_validation(self):
        root = self.module()
        basic = {'files': [{'file_name': 'gate.go', 'mutations': [
            {'line': 2, 'column': 1, 'type': 'CONDITIONALS_BOUNDARY', 'status': 'KILLED'}]}],
            'mutants_killed': 1, 'mutants_lived': 0, 'mutants_not_covered': 0,
            'mutants_not_viable': 0, 'mutants_total': 1}
        self.assertTrue(controls.mutation_score(basic, 'internal/intake', root, 80))
        uncovered = json.loads(json.dumps(basic))
        uncovered['files'][0]['mutations'].append(
            {'line': 2, 'column': 2, 'type': 'CONDITIONALS_NEGATION', 'status': 'NOT COVERED'})
        uncovered['mutants_not_covered'] = 1
        self.assertFalse(controls.mutation_score(uncovered, 'internal/intake', root, 80))
        for status in ('TIMED OUT', 'NOT VIABLE', 'SKIPPED', 'RUNNABLE', 'unknown'):
            bad = json.loads(json.dumps(basic))
            bad['files'][0]['mutations'][0]['status'] = status
            with self.assertRaises(controls.Unjudged):
                controls.mutation_score(bad, 'internal/intake', root, 80)
        basic['mutants_killed'] = 2
        with self.assertRaises(controls.Unjudged):
            controls.mutation_score(basic, 'internal/intake', root, 80)

    def test_driver_rejects_the_gremlins_cpu_cli_false_kill(self):
        root = self.module()
        log = self.root / 'driver.jsonl'
        env = dict(self.env, FACTORY_QUALITY_GO=TOOLS[3], FACTORY_QUALITY_TEST_LOG=str(log))
        p = subprocess.run([sys.executable, str(HERE / 'go_test_driver.py'),
                            'test', '-cpu 1', './internal/intake'],
                           cwd=root, env=env, capture_output=True, text=True)
        self.assertEqual(p.returncode, 2)
        self.assertEqual(json.loads(log.read_text())['outcome'], 'unjudged')

    def test_driver_rejects_a_compilation_error_as_unjudged(self):
        root = self.module()
        self.write('module/internal/intake/broken.go', 'package intake\nvar Broken = Undefined\n')
        log = self.root / 'driver.jsonl'
        env = dict(self.env, FACTORY_QUALITY_GO=TOOLS[3], FACTORY_QUALITY_TEST_LOG=str(log))
        p = subprocess.run([sys.executable, str(HERE / 'go_test_driver.py'),
                            'test', './internal/intake'], cwd=root, env=env,
                           capture_output=True, text=True)
        self.assertEqual(p.returncode, 2)
        self.assertEqual(json.loads(log.read_text())['outcome'], 'unjudged')


if __name__ == '__main__':
    if len(TOOLS) != 4:
        raise SystemExit('supply dupl, govulncheck, gremlins and pinned Go absolute paths')
    unittest.main(verbosity=2)
