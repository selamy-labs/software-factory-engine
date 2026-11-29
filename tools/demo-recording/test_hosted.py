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
        if kind == "single_source_failure_correlated":
            return {
                "kind": kind,
                "healthyControl": {
                    "httpResponses": [{"status": 200, "requestId": "bff-1"}],
                    "ownerReceipts": [{
                        "seq": 1,
                        "request_id": "bff-1",
                        "outcome": "accepted",
                        "grpc_code": "OK",
                        "mode": "PAUSED",
                        "sources": [
                            {"repository": "fictional/project", "status": "fictional/project: observed 2026-11-30T00:00:00Z"},
                            {"repository": "fictional/second", "status": "fictional/second: observed 2026-11-30T00:00:00Z"},
                        ],
                        "fake_calls": [
                            {"repository": "fictional/project", "route": "repos/fictional/project/issues?state=open", "outcome": "ok"},
                            {"repository": "fictional/second", "route": "repos/fictional/second/issues?state=open", "outcome": "ok"},
                        ],
                    }],
                },
                "singleSourceFailure": {
                    "httpResponses": [{"status": 200, "requestId": "bff-1"}],
                    "ownerReceipts": [{
                        "seq": 1,
                        "request_id": "bff-1",
                        "outcome": "accepted",
                        "grpc_code": "OK",
                        "mode": "PAUSED",
                        "sources": [
                            {"repository": "fictional/project", "status": "fictional/project: observed 2026-11-30T00:00:01Z"},
                            {"repository": "fictional/second", "status": "fictional/second: stale — refresh unavailable or incomplete"},
                        ],
                        "fake_calls": [
                            {"repository": "fictional/project", "route": "repos/fictional/project/issues?state=open", "outcome": "ok"},
                            {"repository": "fictional/second", "route": "repos/fictional/second/issues?state=open", "outcome": "failed", "error": "synthetic source unavailable"},
                        ],
                    }],
                },
            }
        if kind == "control_fail_closed_phases":
            return {
                "kind": kind,
                "phases": {
                    "missing": {
                        "scene": "film-control-missing",
                        "control": "missing",
                        "receiptFile": "missing-receipts.jsonl",
                        "httpResponses": [{"status": 200, "requestId": "bff-4"}],
                        "ownerReceipts": [{
                            "seq": 1, "request_id": "bff-4", "scene": "film-control-missing",
                            "control": "missing", "outcome": "accepted", "grpc_code": "OK",
                            "mode": "PAUSED — control unavailable",
                        }],
                    },
                    "malformed": {
                        "scene": "film-control-malformed",
                        "control": "malformed",
                        "receiptFile": "malformed-receipts.jsonl",
                        "httpResponses": [{"status": 200, "requestId": "bff-4"}],
                        "ownerReceipts": [{
                            "seq": 1, "request_id": "bff-4", "scene": "film-control-malformed",
                            "control": "malformed", "outcome": "accepted", "grpc_code": "OK",
                            "mode": "PAUSED — control unavailable",
                        }],
                    },
                    "positive_released": {
                        "scene": "film-released",
                        "control": "released",
                        "receiptFile": "released-receipts.jsonl",
                        "httpResponses": [{"status": 200, "requestId": "bff-4"}],
                        "ownerReceipts": [{
                            "seq": 1, "request_id": "bff-4", "scene": "film-released",
                            "control": "released", "outcome": "accepted", "grpc_code": "OK",
                            "mode": "RELEASED — board remains read-only",
                        }],
                    },
                },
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

    def test_verifies_all_15_hosted_scenarios_and_renders_manifest(self):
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
        self.assertIn("hosted-14-single-source-failure.mp4", comment)
        rec14 = next(r for r in manifest["recordings"] if r["scenario"] == "hosted-14-single-source-failure")
        self.assertEqual(rec14["status"], "implemented")
        self.assertIn("fictional/second fake failed", rec14["wire_receipt_summary"])
        self.assertIn("hosted-15-control-missing-malformed.mp4", comment)
        h15 = next(r for r in manifest["recordings"] if r["scenario"] == "hosted-15-control-missing-malformed")
        self.assertEqual(h15["status"], "implemented")
        self.assertIn("missing-receipts.jsonl", h15["wire_receipt_summary"])
        self.assertIn("malformed-receipts.jsonl", h15["wire_receipt_summary"])
        self.assertIn("released-receipts.jsonl", h15["wire_receipt_summary"])
        self.assertTrue((dest / "hosted-15-control-missing-malformed.mp4").is_file())
        self.assertTrue((dest / "hosted-15-control-missing-malformed.gif").is_file())
        self.assertTrue((dest / "hosted-15-control-missing-malformed.webm").is_file())

    def test_single_source_failure_rejects_shortcut_or_missing_fake_proof(self):
        base = self._receipt_for("single_source_failure_correlated")
        bad_shortcut = dict(base, openGapOwner="specs/002-single-worker-batch-pilot/spec.md")
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-14-single-source-failure", bad_shortcut, "single_source_failure_correlated")

        no_fake_fail = json.loads(json.dumps(base))
        no_fake_fail["singleSourceFailure"]["ownerReceipts"][0]["fake_calls"][1]["outcome"] = "ok"
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-14-single-source-failure", no_fake_fail, "single_source_failure_correlated")

        bad_healthy = json.loads(json.dumps(base))
        bad_healthy["healthyControl"]["ownerReceipts"][0]["fake_calls"][1]["outcome"] = "failed"
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-14-single-source-failure", bad_healthy, "single_source_failure_correlated")

    def test_fails_closed_on_missing_scenario_or_leaked_denied_owner_call(self):
        missing = self._build_archive(skip_id="hosted-15-control-missing-malformed")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(missing, self.root / "bad1", str(self.decoder), str(self.media), "5b2bf197")

        leaked = self._build_archive(corrupt_receipt_id="hosted-04-invalid-session")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(leaked, self.root / "bad2", str(self.decoder), str(self.media), "5b2bf197")



    def test_control_fail_closed_phases_rejects_shared_receipt_or_wrong_mode(self):
        base = self._receipt_for("control_fail_closed_phases")
        self.assertIn("malformed-receipts.jsonl", hosted_mod.validate_wire_receipt("hosted-15", base, "control_fail_closed_phases"))

        bad_shortcut = dict(base, openGapOwner="specs/002-single-worker-batch-pilot/spec.md")
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-15", bad_shortcut, "control_fail_closed_phases")

        shared = json.loads(json.dumps(base))
        shared["phases"]["malformed"]["receiptFile"] = "missing-receipts.jsonl"
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-15", shared, "control_fail_closed_phases")

        wrong_mode = json.loads(json.dumps(base))
        wrong_mode["phases"]["malformed"]["ownerReceipts"][0]["mode"] = "PAUSED"
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-15", wrong_mode, "control_fail_closed_phases")

        missing_phase = json.loads(json.dumps(base))
        del missing_phase["phases"]["positive_released"]
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-15", missing_phase, "control_fail_closed_phases")

if __name__ == "__main__":
    unittest.main()
