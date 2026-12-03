"""Unit tests for hosted story export, fail-closed receipt verification, and MP4/GIF checks."""
import importlib.util
import json
import os
from pathlib import Path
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
        manifest = hosted_mod.verify_hosted_archive(
            archive, dest, str(self.decoder), str(self.media), "5b2bf197",
            run_url="https://example.invalid/runs/1", mp4_encoder=str(self.decoder),
        )
        self.assertEqual(len(manifest["recordings"]), len(hosted_mod.HOSTED_SCENARIOS))
        self.assertTrue((dest / "hosted-manifest.json").is_file())
        comment = (dest / "hosted-evidence-comment.md").read_text(encoding="utf-8")
        self.assertIn("Hosted Operating Board Proof", comment)
        self.assertIn("hosted-11-connection-recovery.mp4", comment)
        self.assertIn("hosted-16-synthetic-story-inspection.mp4", comment)
        self.assertIn("hosted-16-synthetic-story-inspection.gif", comment)

    def test_fails_closed_on_missing_scenario_or_leaked_denied_owner_call(self):
        missing = self._build_archive(skip_id="hosted-15-control-missing-malformed")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(missing, self.root / "bad1", str(self.decoder), str(self.media), "5b2bf197")

        leaked = self._build_archive(corrupt_receipt_id="hosted-04-invalid-session")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(leaked, self.root / "bad2", str(self.decoder), str(self.media), "5b2bf197")


if __name__ == "__main__":
    unittest.main()
