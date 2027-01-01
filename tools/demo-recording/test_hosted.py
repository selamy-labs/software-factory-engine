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
            def phase_receipt(sources, fake_calls):
                return {
                    "httpResponses": [{"status": 200, "requestId": "bff-1"}],
                    "ownerReceipts": [{"seq": 1, "request_id": "bff-1", "outcome": "accepted", "grpc_code": "OK", "mode": "PAUSED", "sources": sources, "fake_calls": fake_calls}],
                }

            return {
                "kind": kind,
                "healthyControl": phase_receipt(
                    [
                        {"repository": "fictional/project", "status": "fictional/project: observed 2026-11-30T00:00:00Z"},
                        {"repository": "fictional/second", "status": "fictional/second: observed 2026-11-30T00:00:00Z"},
                    ],
                    [
                        {"repository": "fictional/project", "route": "repos/fictional/project/issues?state=open", "outcome": "ok"},
                        {"repository": "fictional/second", "route": "repos/fictional/second/issues?state=open", "outcome": "ok"},
                    ],
                ),
                "singleSourceFailure": phase_receipt(
                    [
                        {"repository": "fictional/project", "status": "fictional/project: observed 2026-11-30T00:00:01Z"},
                        {"repository": "fictional/second", "status": "fictional/second: stale — refresh unavailable or incomplete"},
                    ],
                    [
                        {"repository": "fictional/project", "route": "repos/fictional/project/issues?state=open", "outcome": "ok"},
                        {"repository": "fictional/second", "route": "repos/fictional/second/issues?state=open", "outcome": "failed", "error": "synthetic source unavailable"},
                    ],
                ),
            }
        if kind == "control_fail_closed_phases":
            def phase(scene, control, receipt_file, mode):
                return {
                    "scene": scene, "control": control, "receiptFile": receipt_file,
                    "httpResponses": [{"status": 200, "requestId": "bff-4"}],
                    "ownerReceipts": [{"seq": 1, "request_id": "bff-4", "scene": scene, "control": control, "outcome": "accepted", "grpc_code": "OK", "mode": mode}],
                }

            return {
                "kind": kind,
                "phases": {
                    "missing": phase("film-control-missing", "missing", "missing-receipts.jsonl", "PAUSED — control unavailable"),
                    "malformed": phase("film-control-malformed", "malformed", "malformed-receipts.jsonl", "PAUSED — control unavailable"),
                    "positive_released": phase("film-released", "released", "released-receipts.jsonl", "RELEASED — board remains read-only"),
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
        self.assertIn("hosted-14-single-source-failure.mp4", comment)
        rec14 = next(r for r in manifest["recordings"] if r["scenario"] == "hosted-14-single-source-failure")
        self.assertEqual(rec14["status"], "implemented")
        self.assertIn("fictional/second fake failed", rec14["wire_receipt_summary"])
        self.assertIn("hosted-15-control-missing-malformed.mp4", comment)
        h15 = next(r for r in manifest["recordings"] if r["scenario"] == "hosted-15-control-missing-malformed")
        self.assertEqual(h15["status"], "implemented")
        for f in ("missing-receipts.jsonl", "malformed-receipts.jsonl", "released-receipts.jsonl"):
            self.assertIn(f, h15["wire_receipt_summary"])
        for ext in ("mp4", "gif", "webm"):
            self.assertTrue((dest / f"hosted-15-control-missing-malformed.{ext}").is_file())
        self.assertIn("hosted-16-synthetic-story-inspection.mp4", comment)
        self.assertIn("hosted-16-synthetic-story-inspection.gif", comment)

    def test_single_source_failure_rejects_shortcut_or_missing_fake_proof(self):
        base = self._receipt_for("single_source_failure_correlated")
        for mutate in (
            lambda d: d.update(openGapOwner="specs/002-single-worker-batch-pilot/spec.md"),
            lambda d: d["singleSourceFailure"]["ownerReceipts"][0]["fake_calls"][1].update(outcome="ok"),
            lambda d: d["healthyControl"]["ownerReceipts"][0]["fake_calls"][1].update(outcome="failed"),
        ):
            case = json.loads(json.dumps(base))
            mutate(case)
            with self.assertRaises(ValueError):
                hosted_mod.validate_wire_receipt("hosted-14-single-source-failure", case, "single_source_failure_correlated")

    def test_single_source_failure_ignores_unrelated_trailing_receipts(self):
        base = self._receipt_for("single_source_failure_correlated")
        unrelated = {"seq": 99, "request_id": "unrelated-probe", "outcome": "accepted", "grpc_code": "OK", "mode": "PAUSED", "sources": [], "fake_calls": []}
        with_trailing = json.loads(json.dumps(base))
        with_trailing["healthyControl"]["ownerReceipts"].append(unrelated)
        with_trailing["singleSourceFailure"]["ownerReceipts"].append(unrelated)
        self.assertIn("fictional/second fake failed", hosted_mod.validate_wire_receipt("hosted-14-single-source-failure", with_trailing, "single_source_failure_correlated"))

        masked = json.loads(json.dumps(base))
        valid_extra = json.loads(json.dumps(masked["singleSourceFailure"]["ownerReceipts"][0]))
        valid_extra.update(seq=99, request_id="unrelated-probe")
        masked["singleSourceFailure"]["ownerReceipts"][0]["fake_calls"][1]["outcome"] = "ok"
        masked["singleSourceFailure"]["ownerReceipts"].append(valid_extra)
        with self.assertRaises(ValueError):
            hosted_mod.validate_wire_receipt("hosted-14-single-source-failure", masked, "single_source_failure_correlated")

    def test_fails_closed_on_missing_scenario_or_leaked_denied_owner_call(self):
        missing = self._build_archive(skip_id="hosted-15-control-missing-malformed")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(missing, self.root / "bad1", str(self.decoder), str(self.media), "5b2bf197")

        leaked = self._build_archive(corrupt_receipt_id="hosted-04-invalid-session")
        with self.assertRaises(ValueError):
            hosted_mod.verify_hosted_archive(leaked, self.root / "bad2", str(self.decoder), str(self.media), "5b2bf197")

    def test_default_hosted_recording_is_deterministic_without_mp4_encoder(self):
        archive = self._build_archive()
        d1, d2 = self.root / "pinned-1", self.root / "pinned-2"
        m1 = hosted_mod.verify_hosted_archive(archive, d1, str(self.decoder), str(self.media), "5b2bf197", run_url="https://example.invalid/runs/1")
        m2 = hosted_mod.verify_hosted_archive(archive, d2, str(self.decoder), str(self.media), "5b2bf197", run_url="https://example.invalid/runs/1")
        self.assertEqual(m1, m2)
        self.assertEqual((d1 / "hosted-manifest.json").read_bytes(), (d2 / "hosted-manifest.json").read_bytes())
        self.assertEqual((d1 / "hosted-evidence-comment.md").read_bytes(), (d2 / "hosted-evidence-comment.md").read_bytes())
        self.assertEqual(list(d1.glob("*.mp4")), [])
        self.assertTrue(all("mp4_file" not in r and r["video_file"].endswith(".webm") and r["gif_file"].endswith(".gif") for r in m1["recordings"]))
        self.assertIn("hosted-15-control-missing-malformed.webm", (d1 / "hosted-evidence-comment.md").read_text(encoding="utf-8"))

    def test_control_fail_closed_phases_rejects_shared_receipt_or_wrong_mode(self):
        base = self._receipt_for("control_fail_closed_phases")
        self.assertIn("malformed-receipts.jsonl", hosted_mod.validate_wire_receipt("hosted-15", base, "control_fail_closed_phases"))
        for mutate in (
            lambda d: d.update(openGapOwner="specs/002-single-worker-batch-pilot/spec.md"),
            lambda d: d["phases"]["malformed"].update(receiptFile="missing-receipts.jsonl"),
            lambda d: d["phases"]["malformed"]["ownerReceipts"][0].update(mode="PAUSED"),
            lambda d: d["phases"].pop("positive_released"),
        ):
            case = json.loads(json.dumps(base))
            mutate(case)
            with self.assertRaises(ValueError):
                hosted_mod.validate_wire_receipt("hosted-15", case, "control_fail_closed_phases")

if __name__ == "__main__":
    unittest.main()
