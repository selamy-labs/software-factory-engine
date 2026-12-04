"""Unit tests for clean zero-flag public fixture and instrumented owner verification."""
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


pub_mod = load_module("public_fixture", HERE / "public_fixture.py")

FAKE_FIXTURE_SERVER = """#!/usr/bin/env python3
import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import pathlib
import signal
import sys

for bad in ("GH_TOKEN", "GITHUB_TOKEN", "BUILDBUDDY_API_KEY", "OPENROUTER_API_KEY"):
    if bad in os.environ:
        sys.exit(f"unexpected secret env {bad}")

p = argparse.ArgumentParser()
p.add_argument("--receipt-log", default="")
args = p.parse_args()

expected_cred = "synthetic-check-credential"
seq = 0

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/":
            self.send_response(200)
            self.send_header("Content-Type", "text/html")
            self.end_headers()
            self.wfile.write(b'<!doctype html><html><title>Factory operating board</title><script src="./main.js"></script></html>')
            return
        if self.path == "/main.js":
            self.send_response(200)
            self.send_header("Content-Type", "application/javascript")
            self.end_headers()
            self.wfile.write(b"console.log('Operating board');")
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        global seq
        req_id = "bff-1"
        if self.headers.get("Authorization") != f"Bearer {expected_cred}":
            self.send_response(401)
            self.send_header("X-Request-Id", req_id)
            self.end_headers()
            return
        seq += 1
        req_id = f"bff-{seq + 1}"
        if args.receipt_log:
            pathlib.Path(args.receipt_log).write_text(
                json.dumps({
                    "seq": seq,
                    "request_id": req_id,
                    "outcome": "accepted",
                    "grpc_code": "OK",
                    "mode": "PAUSED",
                    "columns": [
                        {"title": "Up next", "count": 1},
                        {"title": "Building", "count": 0},
                        {"title": "Review / CI", "count": 0},
                        {"title": "Done today", "count": 0},
                    ],
                }) + "\\n",
                encoding="utf-8",
            )
        body = json.dumps({
            "view": {
                "mode": "PAUSED",
                "sources": [{"repository": "fictional/project", "status": "observed"}],
                "columns": [{"title": t} for t in ("Up next", "Building", "Review / CI", "Done today")],
            }
        }).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("X-Request-Id", req_id)
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args):
        return

server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
print(json.dumps({"origin": f"http://127.0.0.1:{server.server_port}", "token": expected_cred}), flush=True)
server.serve_forever()
"""

FAKE_FACTORYBOARD = """#!/usr/bin/env python3
import sys
if len(sys.argv) == 1:
    print("factoryboard: --config /absolute/path/to/board.json is required; use //bff/testfixture", file=sys.stderr)
    sys.exit(1)
sys.exit(0)
"""


class PublicFixtureVerificationTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="pub-fixture-test-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.fixture_bin = self.root / "testfixture"
        self.fixture_bin.write_text(FAKE_FIXTURE_SERVER, encoding="utf-8")
        self.fixture_bin.chmod(0o755)
        self.board_bin = self.root / "factoryboard"
        self.board_bin.write_text(FAKE_FACTORYBOARD, encoding="utf-8")
        self.board_bin.chmod(0o755)

    def test_verifies_zero_flag_fixture_instrumented_receipt_and_config_guidance(self):
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "GH_TOKEN": "should-be-stripped",
            "GITHUB_TOKEN": "should-be-stripped",
            "BUILDBUDDY_API_KEY": "should-be-stripped",
            "OPENROUTER_API_KEY": "should-be-stripped",
        }
        result = pub_mod.run_public_fixture_verification(
            self.fixture_bin,
            "abc1234",
            run_url="https://github.com/selamy-labs/software-factory-engine/actions/runs/42",
            factoryboard_bin=self.board_bin,
            env=env,
        )
        self.assertFalse(result["credentials_present"])
        self.assertEqual(
            result["commit_url"],
            "https://github.com/selamy-labs/software-factory-engine/commit/abc1234",
        )
        self.assertEqual(result["default_run"]["index_status"], 200)
        self.assertEqual(result["default_run"]["unauth_status"], 401)
        self.assertEqual(result["default_run"]["auth_status"], 200)
        self.assertEqual(result["default_run"]["mode"], "PAUSED")
        self.assertEqual(
            result["instrumented_owner_run"]["wire_receipt"]["outcome"],
            "accepted",
        )
        self.assertEqual(result["missing_config_check"]["exit_code"], 1)
        self.assertNotIn("synthetic-check-credential", json.dumps(result))

    def test_rejects_bad_factoryboard_config_behavior(self):
        bad_board = self.root / "badboard"
        bad_board.write_text("#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n", encoding="utf-8")
        bad_board.chmod(0o755)
        with self.assertRaises(RuntimeError):
            pub_mod.verify_missing_config_guidance(bad_board, {"PATH": os.environ.get("PATH", "/usr/bin:/bin")})


if __name__ == "__main__":
    unittest.main()
