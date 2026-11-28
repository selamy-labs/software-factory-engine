"""Unit and PTY tests for tools/demo-recording/gaps.py."""
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import unittest

HERE = Path(__file__).resolve().parent


def load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


gaps_mod = load_module("gaps_mod", HERE / "gaps.py")
verify_mod = load_module("verify_mod", HERE / "verify.py")

FAKE_RESTART_DAEMON = """#!/usr/bin/env python3
import argparse, os, pathlib, signal, socket, sys, time

p = argparse.ArgumentParser()
for flag in ("--state-dir", "--listen", "--launcher", "--bundle", "--base", "--profile"):
    p.add_argument(flag, required=True)
args = p.parse_args()
state_dir = pathlib.Path(args.state_dir)
count_file = state_dir / "boot_count"
boot = int(count_file.read_text()) + 1 if count_file.exists() else 1
count_file.write_text(str(boot), encoding="utf-8")
token_path = state_dir / "core.token"
token_path.write_text((f"{boot:02x}" * 32), encoding="utf-8")
os.chmod(token_path, 0o600)
host, port = args.listen.rsplit(":", 1)
sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
sock.bind((host, int(port)))
sock.listen(5)
running = True
signal.signal(signal.SIGTERM, lambda *_: globals().update(running=False))
signal.signal(signal.SIGINT, lambda *_: globals().update(running=False))
while running:
    time.sleep(0.05)
sock.close()
"""

FAKE_CTL = """#!/usr/bin/env python3
import argparse, json, pathlib, sys

if len(sys.argv) <= 1:
    print("usage: factoryctl admit ...\\n       factoryctl park ...", file=sys.stderr); sys.exit(1)
sub = sys.argv[1]
if sub == "admit":
    print("factoryctl: --state-bucket or FACTORY_STATE_BUCKET is required", file=sys.stderr); sys.exit(1)
p = argparse.ArgumentParser()
for f in ("--endpoint", "--token-file", "--key", "--repository", "--label", "--model-key", "--requester", "--name", "--artifact"):
    p.add_argument(f, default="")
for f in ("--issue", "--epoch"):
    p.add_argument(f, type=int, default=0)
a = p.parse_args(sys.argv[2:])

tf = pathlib.Path(a.token_file)
if len(tf.read_text().strip()) != 64:
    print("cli: invalid authorization token", file=sys.stderr); sys.exit(1)
expected = tf.parent / "core.token" if (tf.parent / "core.token").exists() else tf.parent / "state-restart" / "core.token"
# Check matching token against active boot directory if restarted.
for cand in (tf.parent / "core.token", tf.parent / "state-restart" / "core.token"):
    if cand.exists():
        expected = cand
        break
if tf.read_text().strip() != expected.read_text().strip():
    print("rpc error: code = Unauthenticated desc = local authorization required", file=sys.stderr); sys.exit(1)
if sub == "submit":
    (expected.parent / "submitted.json").write_text("1")
    print(json.dumps({"decision": {"outcome": "OUTCOME_ADMITTED", "item": "items/job-1"}, "item": {"name": "items/job-1"}})); sys.exit(0)
if sub == "status":
    if a.name == "BAD":
        print("rpc error: code = InvalidArgument desc = invalid item name", file=sys.stderr); sys.exit(1)
    print(json.dumps({"item": {"name": "items/job-1", "state": "STATE_AWAITING_PUBLISH", "attempts": [{"epoch": 1, "outcome": "OUTCOME_SUCCEEDED"}]}})); sys.exit(0)
if sub == "result":
    if a.artifact == "bad":
        print("rpc error: code = InvalidArgument desc = invalid artifact name", file=sys.stderr); sys.exit(1)
    if a.epoch == 9:
        print("rpc error: code = NotFound desc = artifact not found", file=sys.stderr); sys.exit(1)
    print(json.dumps({"name": f"{a.name}/attempts/{a.epoch}/artifacts/{a.artifact}", "content": "Zml4dHVyZQ=="})); sys.exit(0)
sys.exit(1)
"""


class CliGapRecordingTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="factory-cli-gaps-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)

    def write_exec(self, name: str, content: str) -> Path:
        path = self.root / name
        path.write_text(content, encoding="utf-8")
        path.chmod(0o700)
        return path

    def test_records_restart_reopen_and_format_rejections_without_secret_leaks(self):
        daemon = self.write_exec("e2etestdaemon", FAKE_RESTART_DAEMON)
        ctl = self.write_exec("factoryctl", FAKE_CTL)
        profile = self.root / "standard-v1.json"
        profile.write_text('{"name":"standard-v1"}\n', encoding="utf-8")
        out_dir = self.root / "gaps"
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": str(self.root),
            "TMPDIR": str(self.root),
            "FACTORYCTL": str(ctl),
            "FACTORY_CORE_DAEMON": str(daemon),
            "FACTORY_PROFILE": str(profile),
        }

        casts = gaps_mod.record_gap_cli_scenarios(out_dir, env=env, repo_root=self.root)
        self.assertEqual([c.name for c in casts], ["gap-cli-restart-reopen.cast", "gap-cli-formats-rejections.cast"])
        for cast in casts:
            verify_mod.validate_cast(cast)
        restart_text = casts[0].read_text(encoding="utf-8")
        self.assertIn("Unauthenticated", restart_text)
        self.assertIn("OUTCOME_SUCCEEDED", restart_text)
        self.assertNotIn("01" * 32, restart_text)
        self.assertNotIn("02" * 32, restart_text)
        fmt_text = casts[1].read_text(encoding="utf-8")
        for token in ("factoryctl admit", "InvalidArgument", "NotFound", "invalid authorization token"):
            self.assertIn(token, fmt_text)


if __name__ == "__main__":
    unittest.main()
