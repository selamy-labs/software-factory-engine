"""Unit tests for hosted story export, fail-closed receipt verification, and MP4/GIF checks."""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from zipfile import ZipFile

HERE = Path(__file__).resolve().parent


def load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


hosted_mod = load_module("hosted", HERE / "hosted.py")


FAKE_FFMPEG = """#!/usr/bin/env python3
import pathlib, sys
args = sys.argv[1:]
out = args[-1]
if out != "/dev/null":
    pathlib.Path(out).parent.mkdir(parents=True, exist_ok=True)
    if "%06d" in out:
        for idx in range(1, 23):
            pathlib.Path(out.replace("%06d", f"{idx:06d}")).write_bytes(b"png")
    else:
        pathlib.Path(out).write_bytes(b"mp4bytes")
"""

FAKE_MEDIA = """#!/usr/bin/env python3
import json, pathlib, sys
cmd = sys.argv[1]
if cmd == "bright-ratio":
    print(json.dumps({"frames": 22, "bright_pixels": 5000, "total_pixels": 10000, "bright_ratio": 0.5, "bright_ratio_fixed": "0.5000"}))
elif cmd == "frames-to-gif":
    out = sys.argv[sys.argv.index("--out") + 1]
    pathlib.Path(out).write_bytes(b"GIF89a")
    print(json.dumps({"frames": 22}))
elif cmd == "verify-gif":
    print(json.dumps({"frames": 22}))
else:
    sys.exit(1)
"""


class HostedVerificationTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="hosted-test-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.decoder = self.root / "ffmpeg"
        self.decoder.write_text(FAKE_FFMPEG, encoding="utf-8")
        self.decoder.chmod(0o755)
        self.media = self.root / "media"
        self.media.write_text(FAKE_MEDIA, encoding="utf-8")
        self.media.chmod(0o755)

    def _receipt_for(self, kind: str) -> dict:
        if kind == "zero_call_denied":
            return {"kind": kind, "httpResponses": [{"status": 401, "requestId": "bff-1"}], "ownerReceipts": []}
        if kind == "phone_signout_revoked":
            return {
                "kind": kind,
                "httpResponses": [{"status": 200, "requestId": "bff-1"}],
                "ownerCallsBeforeSignOut": 1,
                "ownerCallsAfterSignOut": 0,
                "postSignOutFetchStatus": 401,
            }
        if kind == "degraded_recovered":
            return {
                "kind": kind,
                "httpResponses": [
                    {"status": 200, "requestId": "bff-1"},
                    {"status": 503, "requestId": "bff-2"},
                    {"status": 200, "requestId": "bff-3"},
                ],
                "ownerReceipts": [
                    {"seq": 1, "request_id": "bff-1", "outcome": "accepted", "grpc_code": "OK", "mode": "PAUSED"},
                    {"seq": 2, "request_id": "bff-2", "outcome": "degraded_outage", "grpc_code": "Unavailable"},
                    {"seq": 3, "request_id": "bff-3", "outcome": "accepted", "grpc_code": "OK", "mode": "PAUSED"},
                ],
            }
        return {
            "kind": "accepted_correlated",
            "httpResponses": [{"status": 200, "requestId": "bff-1"}],
            "ownerReceipts": [{"seq": 1, "request_id": "bff-1", "outcome": "accepted", "grpc_code": "OK", "mode": "PAUSED"}],
        }

    def _build_archive(self, skip_id: str = "", corrupt_receipt_id: str = "") -> Path:
        archive = self.root / "outputs.zip"
        specs = []
        with ZipFile(archive, "w") as bundle:
            for item in hosted_mod.HOSTED_SCENARIOS:
                sid = item["id"]
                if sid == skip_id:
                    continue
                vid_path = f"/tmp/out/{sid}/video.webm"
                rec_path = f"/tmp/out/{sid}/wire-receipt.json"
                bundle.writestr(f"playwright/{sid}/video.webm", b"webm-bytes")
                receipt = self._receipt_for(item["receipt_kind"])
                if sid == corrupt_receipt_id:
                    receipt = {"kind": "zero_call_denied", "httpResponses": [], "ownerReceipts": [{"seq": 1}]}
                bundle.writestr(f"playwright/{sid}/wire-receipt.json", json.dumps(receipt))
                specs.append({
                    "title": item["title"],
                    "tests": [{
                        "results": [{
                            "status": "passed",
                            "attachments": [
                                {"name": "video", "path": vid_path},
                                {"name": "wire-receipt", "path": rec_path},
                            ],
                        }],
                    }],
                })
            bundle.writestr("report.json", json.dumps({"suites": [{"specs": specs}]}))
        return archive

    def test_verifies_all_hosted_scenarios_and_renders_manifest(self):
        archive = self._build_archive()
        dest = self.root / "hosted-out"
        pub_path = self.root / "public-fixture-result.json"
        pub_path.write_text(json.dumps({
            "commit": "5b2bf197",
            "default_run": {
                "index_status": 200,
                "unauth_status": 401,
                "auth_status": 200,
                "mode": "PAUSED",
                "columns": ["Up next", "Building", "Review / CI", "Done today"],
            },
            "instrumented_owner_run": {
                "wire_receipt": {
                    "seq": 1,
                    "request_id": "bff-2",
                    "outcome": "accepted",
                    "grpc_code": "OK",
                },
            },
            "missing_config_check": {
                "exit_code": 1,
                "stderr": "factoryboard: --config /absolute/path/to/board.json is required",
            },
        }), encoding="utf-8")
        manifest = hosted_mod.verify_hosted_archive(
            archive, dest, str(self.decoder), str(self.media), "5b2bf197",
            run_url="https://github.com/selamy-labs/software-factory-engine/actions/runs/1",
            mp4_encoder=str(self.decoder),
            public_fixture_result=pub_path,
        )
        self.assertEqual(len(manifest["recordings"]), len(hosted_mod.HOSTED_SCENARIOS))
        self.assertTrue((dest / "hosted-manifest.json").is_file())
        self.assertEqual(
            manifest["commit_url"],
            "https://github.com/selamy-labs/software-factory-engine/commit/5b2bf197",
        )
        comment = (dest / "hosted-evidence-comment.md").read_text(encoding="utf-8")
        self.assertIn("Hosted Operating Board Proof", comment)
        self.assertIn("[`5b2bf197`](https://github.com/selamy-labs/software-factory-engine/commit/5b2bf197)", comment)
        self.assertIn("hosted-11-connection-recovery.mp4", comment)
        self.assertIn("Clean-Checkout Public Fixture Result", comment)
        self.assertIn("bff-2", comment)
        self.assertIn("hosted-16-synthetic-story-inspection.mp4", comment)
        self.assertIn("hosted-16-synthetic-story-inspection.gif", comment)

    def test_fails_closed_on_missing_scenario_or_leaked_denied_owner_call(self):
        missing = self._build_archive(skip_id="hosted-15-control-missing-malformed")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(missing, self.root / "bad1", str(self.decoder), str(self.media), "5b2bf197")

        leaked = self._build_archive(corrupt_receipt_id="hosted-04-invalid-session")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(leaked, self.root / "bad2", str(self.decoder), str(self.media), "5b2bf197")

    def _extract_ci_summary_script(self) -> str:
        ci_path = HERE.parent.parent / ".github" / "workflows" / "ci.yml"
        lines = ci_path.read_text(encoding="utf-8").splitlines()
        marker = "- name: Link recordings in the run summary"
        start = next((i for i, line in enumerate(lines) if marker in line), -1)
        self.assertGreaterEqual(start, 0, f"missing step {marker!r} in {ci_path}")
        run_idx = next((i for i in range(start + 1, len(lines)) if lines[i].strip() == "run: |"), -1)
        self.assertGreater(run_idx, start, "missing run: | block for summary step")
        indent = len(lines[run_idx + 1]) - len(lines[run_idx + 1].lstrip(" "))
        script_lines = []
        for line in lines[run_idx + 1:]:
            if line and not line.startswith(" " * indent):
                break
            script_lines.append(line[indent:] if len(line) >= indent else "")
        script = "\n".join(script_lines)
        self.assertTrue(script.strip())
        return script

    def _run_ci_summary_step(self, github_sha: str, pr_head_sha: str) -> str:
        demo_out = self.root / f"demo-{github_sha}-{pr_head_sha or 'none'}"
        (demo_out / "film-scenes").mkdir(parents=True, exist_ok=True)
        (demo_out / "hosted").mkdir(parents=True, exist_ok=True)
        (demo_out / "demo-evidence-comment.md").write_text("demo-evidence\n", encoding="utf-8")
        (demo_out / "feature-scene-map.md").write_text("feature-map\n", encoding="utf-8")
        (demo_out / "film-scenes" / "demo-evidence-comment.md").write_text("film-evidence\n", encoding="utf-8")
        (demo_out / "hosted" / "hosted-evidence-comment.md").write_text("hosted-evidence\n", encoding="utf-8")
        summary_file = demo_out / "step-summary.md"
        repo = "selamy-labs/software-factory-engine"
        server = "https://github.com"
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "RECORDINGS": f"{server}/{repo}/actions/runs/99",
            "DEMO_OUTPUT": str(demo_out),
            "CI_REVISION_URL": f"{server}/{repo}/commit/{github_sha}",
            "PR_HEAD_SHA": pr_head_sha,
            "GITHUB_SHA": github_sha,
            "GITHUB_SERVER_URL": server,
            "GITHUB_REPOSITORY": repo,
            "GITHUB_STEP_SUMMARY": str(summary_file),
        }
        subprocess.run(["bash", "-euo", "pipefail", "-c", self._extract_ci_summary_script()], env=env, check=True)
        return summary_file.read_text(encoding="utf-8")

    def test_ci_run_summary_distinguishes_merge_commit_from_pr_head(self):
        pr_summary = self._run_ci_summary_step("merge1111", "head2222")
        self.assertNotIn("Tested PR head", pr_summary)
        self.assertIn("[Tested merge commit](https://github.com/selamy-labs/software-factory-engine/commit/merge1111)", pr_summary)
        self.assertIn(
            "Triggering PR head (tested via merge commit `merge1111`, not standalone): [`head2222`](https://github.com/selamy-labs/software-factory-engine/commit/head2222)",
            pr_summary,
        )
        self.assertIn("hosted-evidence", pr_summary)

        push_summary = self._run_ci_summary_step("main3333", "")
        self.assertIn("[Tested revision](https://github.com/selamy-labs/software-factory-engine/commit/main3333)", push_summary)
        self.assertNotIn("Tested merge commit", push_summary)
        self.assertNotIn("Triggering PR head", push_summary)
        self.assertNotIn("Tested PR head", push_summary)

        exact_head_summary = self._run_ci_summary_step("head2222", "head2222")
        self.assertIn("[Tested revision](https://github.com/selamy-labs/software-factory-engine/commit/head2222)", exact_head_summary)
        self.assertNotIn("Tested merge commit", exact_head_summary)
        self.assertNotIn("Triggering PR head", exact_head_summary)


if __name__ == "__main__":
    unittest.main()
