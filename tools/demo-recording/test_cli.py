"""Unit and PTY harness tests for tools/demo-recording/cli.py."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = Path(__file__).resolve().parent


def load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


verify_mod = load_module("verify", HERE / "verify.py")

FAKE_DAEMON_SCRIPT = """#!/usr/bin/env python3
import argparse, os, pathlib, signal, socket, sys, time

p = argparse.ArgumentParser()
for flag in ("--state-dir", "--listen", "--launcher", "--bundle", "--base", "--profile"):
    p.add_argument(flag, required=True)
args = p.parse_args()
state_dir, launcher = pathlib.Path(args.state_dir), pathlib.Path(args.launcher)
if (state_dir.stat().st_mode & 0o777) != 0o700 or launcher.name != "launcher" or not os.access(launcher, os.X_OK) or "cmd/launcher" in str(launcher):
    sys.exit("invalid daemon environment")
token_path = state_dir / "core.token"
token_path.write_text(os.environ.get("FAKE_TOKEN", "a1" * 32), encoding="utf-8")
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

FAKE_FACTORYCTL_SCRIPT = """#!/usr/bin/env python3
import argparse, json, pathlib, sys

sub = sys.argv[1] if len(sys.argv) > 1 else ""
p = argparse.ArgumentParser()
for f in ("--endpoint", "--token-file", "--key", "--repository", "--label", "--model-key", "--requester", "--name", "--artifact"):
    p.add_argument(f, default="")
for f in ("--issue", "--epoch"):
    p.add_argument(f, type=int, default=0)
a = p.parse_args(sys.argv[2:])

if not a.endpoint.startswith("127.0.0.1:"):
    print("cli: endpoint must be a loopback IP and port", file=sys.stderr); sys.exit(1)
expected = pathlib.Path(a.token_file).parent / "core.token" if a.token_file else None
if not a.token_file or not expected.exists() or pathlib.Path(a.token_file).read_text().strip() != expected.read_text().strip():
    print("rpc error: code = Unauthenticated desc = local authorization required", file=sys.stderr); sys.exit(1)
marker = pathlib.Path(a.token_file).parent / "submitted.json"

if sub == "submit":
    if a.model_key != "projects/example-factory/secrets/example-model-parent":
        print(json.dumps({"decision": {"outcome": "OUTCOME_REJECTED", "reasons": ["REJECTION_REASON_MODEL_KEY_NOT_ALLOWED"]}})); sys.exit(0)
    if marker.exists() and json.loads(marker.read_text())["issue"] != a.issue:
        print("rpc error: code = AlreadyExists desc = request key conflict", file=sys.stderr); sys.exit(1)
    marker.write_text(json.dumps({"key": a.key, "issue": a.issue}))
    print(json.dumps({"decision": {"outcome": "OUTCOME_ADMITTED", "item": "items/job-1"}, "item": {"name": "items/job-1"}})); sys.exit(0)
if sub == "status":
    if a.name == "items/missing" or not marker.exists():
        print("rpc error: code = NotFound desc = item not found", file=sys.stderr); sys.exit(1)
    if "state-fail" in a.token_file:
        print(json.dumps({"item": {"name": "items/job-1", "state": "STATE_PARKED", "epoch": 1, "attempts": [{"epoch": 1, "outcome": "OUTCOME_SEMANTIC_FAILURE"}]}})); sys.exit(0)
    print(json.dumps({"item": {"name": "items/job-1", "state": "STATE_AWAITING_PUBLISH", "epoch": 1, "attempts": [{"epoch": 1, "outcome": "OUTCOME_SUCCEEDED"}]}})); sys.exit(0)
if sub == "result":
    if a.artifact == "worker-log" or not marker.exists():
        print("rpc error: code = NotFound desc = artifact not found", file=sys.stderr); sys.exit(1)
    print(json.dumps({"name": f"{a.name}/attempts/{a.epoch}/artifacts/{a.artifact}", "content": "Zml4dHVyZQ=="})); sys.exit(0)
sys.exit(1)
"""


class CliRecordingTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="factory-cli-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cli_mod = load_module("cli_demo", HERE / "cli.py")

    def write_exec(self, name: str, content: str) -> Path:
        path = self.root / name
        path.write_text(content, encoding="utf-8")
        path.chmod(0o700)
        return path

    def test_records_paced_valid_cast_without_leaking_tokens_or_sleeping(self):
        # Arrange
        daemon = self.write_exec("e2etestdaemon", FAKE_DAEMON_SCRIPT)
        factoryctl = self.write_exec("factoryctl", FAKE_FACTORYCTL_SCRIPT)
        profile = self.root / "standard-v1.json"
        profile.write_text('{"name":"standard-v1"}\n', encoding="utf-8")
        out_dir = self.root / "out"
        secret_token = "deadbeef" * 8
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": str(self.root),
            "TMPDIR": str(self.root),
            "FACTORYCTL": str(factoryctl),
            "FACTORY_CORE_DAEMON": str(daemon),
            "FACTORY_PROFILE": str(profile),
            "FACTORY_LAUNCHER": str(self.root / "cmd/launcher/launcher"),
            "FAKE_TOKEN": secret_token,
        }

        # Act
        t0 = time.monotonic()
        cast_path = self.cli_mod.run_recording(out_dir, env=env, repo_root=self.root)
        wall_elapsed = time.monotonic() - t0

        # Assert
        self.assertEqual(cast_path, out_dir / "cli.cast")
        verify_mod.validate_cast(cast_path)
        lines = cast_path.read_text(encoding="utf-8").splitlines()
        header = json.loads(lines[0])
        events = [json.loads(line) for line in lines[1:]]
        self.assertIn("dwell", header["timing_normalization"])
        self.assertEqual(header["duration"], events[-1][0])
        self.assertGreater(events[-1][0], 50.0)
        self.assertLess(wall_elapsed, 30.0)
        self.assertLess(wall_elapsed, events[-1][0] - 20.0)
        self.assertEqual(events[-1][2], "")
        self.assertGreaterEqual(round(events[-1][0] - events[-2][0], 3), self.cli_mod.FINAL_HOLD_S)
        section_gaps = [
            round(events[i + 1][0] - events[i][0], 3)
            for i in range(len(events) - 2)
            if events[i][2].startswith("[exit ") and events[i + 1][2].startswith("\r\n$ ")
        ]
        self.assertGreaterEqual(len(section_gaps), 14)
        self.assertTrue(all(2.5 <= gap <= 4.0 for gap in section_gaps), section_gaps)
        chapters = json.loads((out_dir / "cli-chapters.json").read_text(encoding="utf-8"))["chapters"]
        self.assertEqual([c["id"] for c in chapters], [
            "chapter-cli-guardrails", "chapter-cli-admission", "chapter-cli-artifacts", "chapter-cli-failure-recovery",
        ])
        cast_text = "\n".join(lines[1:])
        self.assertNotIn(secret_token, cast_text)
        self.assertIn("$REJECT_ENDPOINT", cast_text)
        self.assertIn("$RECOVER_ENDPOINT", cast_text)
        for token in ("Unauthenticated", "NotFound", "AlreadyExists", "OUTCOME_ADMITTED", "OUTCOME_SUCCEEDED", "OUTCOME_SEMANTIC_FAILURE", "STATE_PARKED", "OUTCOME_REJECTED", "patch", "worker-log"):
            self.assertIn(token, cast_text)

    def test_synthetic_launchers_upload_outcomes_and_require_start_byte(self):
        # Arrange
        bundle, _ = self.cli_mod.create_synthetic_bundle(self.root)
        launcher = self.cli_mod.write_synthetic_launcher(self.root)
        fail_launcher = self.cli_mod.write_synthetic_launcher(self.root, self.cli_mod.SYNTHETIC_FAILING_LAUNCHER, subdir="fail-bin")
        uploaded = {}

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path == "/creds":
                    payload = json.dumps({
                        "epoch": 1,
                        "source_bundle_url": f"http://127.0.0.1:{self.server.server_port}/bundle",
                        "manifest_upload_url": f"http://127.0.0.1:{self.server.server_port}/manifest",
                        "log_upload_urls": {
                            "patch.diff": f"http://127.0.0.1:{self.server.server_port}/patch",
                            "test-result.json": f"http://127.0.0.1:{self.server.server_port}/test-result",
                        },
                    }).encode("utf-8")
                    self.send_response(200); self.end_headers(); self.wfile.write(payload); return
                if self.path == "/bundle":
                    self.send_response(200); self.end_headers(); self.wfile.write(bundle.read_bytes()); return
                self.send_response(404); self.end_headers()

            def do_PUT(self):
                uploaded[self.path] = self.rfile.read(int(self.headers.get("Content-Length", "0")))
                self.send_response(200); self.end_headers()

            def log_message(self, *_args):
                return

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.shutdown); self.addCleanup(server.server_close)
        env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(self.root), "TMPDIR": str(self.root), "FACTORY_CREDENTIALS_URL": f"http://127.0.0.1:{server.server_port}/creds"}

        # Act
        refused = subprocess.run([str(launcher)], cwd=self.root, env=env, input=b"", capture_output=True)
        ok = subprocess.run([str(launcher)], cwd=self.root, env=env, input=b"\x01", capture_output=True)
        fail_ok = subprocess.run([str(fail_launcher)], cwd=self.root, env=env, input=b"\x01", capture_output=True)

        # Assert
        self.assertEqual(refused.returncode, 70)
        self.assertEqual(ok.returncode, 0, ok.stderr.decode("utf-8", "replace"))
        self.assertIn(b"after", uploaded["/patch"])
        self.assertEqual(fail_ok.returncode, 0, fail_ok.stderr.decode("utf-8", "replace"))
        self.assertEqual(json.loads(uploaded["/test-result"]), {"passed": False, "failed": "go-format"})
        self.assertEqual(json.loads(uploaded["/manifest"])["outcome"], "semantic_failure")

    def test_guardrails_cleanup_and_env_filtering(self):
        out_dir = self.root / "out"
        with self.assertRaises(FileNotFoundError):
            self.cli_mod.run_recording(out_dir, env={"FACTORYCTL": "/missing/ctl", "FACTORY_CORE_DAEMON": "/missing/daemon"}, repo_root=self.root)
        self.assertFalse((out_dir / "cli.cast").exists())
        with self.assertRaises(RuntimeError):
            self.cli_mod.assert_no_secrets([[0.1, "o", "Bearer secret-value"]], ["secret-value"])
        cleaned = self.cli_mod.clean_child_env({"PATH": "/usr/bin", "GH_TOKEN": "s", "OPENROUTER_API_KEY": "k", "BUILDBUDDY_API_KEY": "b", "KEEP": "1"}, self.root)
        self.assertEqual(cleaned["KEEP"], "1")
        for blocked in ("GH_TOKEN", "OPENROUTER_API_KEY", "BUILDBUDDY_API_KEY"):
            self.assertNotIn(blocked, cleaned)
        for argv, zero, need in (
            ([sys.executable, "-c", "import sys; sys.exit(2)"], True, []),
            ([sys.executable, "-c", "print('ok')"], False, []),
            ([sys.executable, "-c", "print('hello')"], True, ["missing"]),
        ):
            with self.assertRaises(RuntimeError):
                self.cli_mod.record_command([], 0.0, "cmd", argv, os.environ, zero, need)
        proc = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(10)"], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.cli_mod.stop_process(proc)
        self.assertTrue(proc.stdout.closed and proc.stderr.closed)


if __name__ == "__main__":
    unittest.main()
