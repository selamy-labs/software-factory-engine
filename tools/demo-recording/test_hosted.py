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
        if kind == "single_source_failure_correlated":
            def phase_receipt(sources, fake_calls):
                return {
                    "httpResponses": [{"status": 200, "requestId": "bff-1"}],
                    "ownerReceipts": [{
                        "seq": 1,
                        "request_id": "bff-1",
                        "outcome": "accepted",
                        "grpc_code": "OK",
                        "mode": "PAUSED",
                        "sources": sources,
                        "fake_calls": fake_calls,
                    }],
                }

            obs_p = "fictional/project: observed 2026-11-30T00:00:00Z"
            obs_s = "fictional/second: observed 2026-11-30T00:00:00Z"
            obs_p2 = "fictional/project: observed 2026-11-30T00:00:01Z"
            stale_s = (
                "fictional/second: stale — refresh unavailable or incomplete"
            )
            p_route = "repos/fictional/project/issues?state=open"
            s_route = "repos/fictional/second/issues?state=open"
            return {
                "kind": kind,
                "healthyControl": phase_receipt(
                    [
                        {"repository": "fictional/project", "status": obs_p},
                        {"repository": "fictional/second", "status": obs_s},
                    ],
                    [
                        {
                            "repository": "fictional/project",
                            "route": p_route,
                            "outcome": "ok",
                        },
                        {
                            "repository": "fictional/second",
                            "route": s_route,
                            "outcome": "ok",
                        },
                    ],
                ),
                "singleSourceFailure": phase_receipt(
                    [
                        {"repository": "fictional/project", "status": obs_p2},
                        {"repository": "fictional/second", "status": stale_s},
                    ],
                    [
                        {
                            "repository": "fictional/project",
                            "route": p_route,
                            "outcome": "ok",
                        },
                        {
                            "repository": "fictional/second",
                            "route": s_route,
                            "outcome": "failed",
                            "error": "synthetic source unavailable",
                        },
                    ],
                ),
            }
        if kind == "control_fail_closed_phases":
            def phase(scene, control, receipt_file, mode):
                return {
                    "scene": scene,
                    "control": control,
                    "receiptFile": receipt_file,
                    "httpResponses": [{"status": 200, "requestId": "bff-4"}],
                    "ownerReceipts": [{
                        "seq": 1,
                        "request_id": "bff-4",
                        "scene": scene,
                        "control": control,
                        "outcome": "accepted",
                        "grpc_code": "OK",
                        "mode": mode,
                    }],
                }

            return {
                "kind": kind,
                "phases": {
                    "missing": phase(
                        "film-control-missing",
                        "missing",
                        "missing-receipts.jsonl",
                        "PAUSED — control unavailable",
                    ),
                    "malformed": phase(
                        "film-control-malformed",
                        "malformed",
                        "malformed-receipts.jsonl",
                        "PAUSED — control unavailable",
                    ),
                    "positive_released": phase(
                        "film-released",
                        "released",
                        "released-receipts.jsonl",
                        "RELEASED — board remains read-only",
                    ),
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
                "stderr": (
                    "factoryboard: --config /absolute/path/to/board.json is required"
                ),
            },
        }), encoding="utf-8")
        run_url = (
            "https://github.com/selamy-labs/software-factory-engine/actions/runs/1"
        )
        manifest = hosted_mod.verify_hosted_archive(
            archive,
            dest,
            str(self.decoder),
            str(self.media),
            "5b2bf197",
            run_url=run_url,
            mp4_encoder=str(self.decoder),
            public_fixture_result=pub_path,
        )
        self.assertEqual(len(manifest["recordings"]), len(hosted_mod.HOSTED_SCENARIOS))
        self.assertTrue((dest / "hosted-manifest.json").is_file())
        commit_url = (
            "https://github.com/selamy-labs/software-factory-engine/commit/5b2bf197"
        )
        assert manifest["commit_url"] == commit_url
        comment = (dest / "hosted-evidence-comment.md").read_text(encoding="utf-8")
        self.assertIn("Hosted Operating Board Proof", comment)
        assert f"[`5b2bf197`]({commit_url})" in comment
        self.assertIn("hosted-11-connection-recovery.mp4", comment)
        assert "hosted-14-single-source-failure.mp4" in comment
        rec14 = next(
            r
            for r in manifest["recordings"]
            if r["scenario"] == "hosted-14-single-source-failure"
        )
        assert rec14["status"] == "implemented"
        assert "fictional/second fake failed" in rec14["wire_receipt_summary"]
        assert "hosted-15-control-missing-malformed.mp4" in comment
        h15 = next(
            r
            for r in manifest["recordings"]
            if r["scenario"] == "hosted-15-control-missing-malformed"
        )
        assert h15["status"] == "implemented"
        for f in (
            "missing-receipts.jsonl",
            "malformed-receipts.jsonl",
            "released-receipts.jsonl",
        ):
            assert f in h15["wire_receipt_summary"]
        for ext in ("mp4", "gif", "webm"):
            assert (dest / f"hosted-15-control-missing-malformed.{ext}").is_file()
        assert "Clean-Checkout Public Fixture Result" in comment
        assert "bff-2" in comment

    def test_single_source_failure_rejects_shortcut_or_missing_fake_proof(self):
        base = self._receipt_for("single_source_failure_correlated")
        for mutate in (
            lambda d: d.update(
                openGapOwner="specs/002-single-worker-batch-pilot/spec.md"
            ),
            lambda d: d["singleSourceFailure"]["ownerReceipts"][0]["fake_calls"][
                1
            ].update(outcome="ok"),
            lambda d: d["healthyControl"]["ownerReceipts"][0]["fake_calls"][1].update(
                outcome="failed"
            ),
        ):
            case = json.loads(json.dumps(base))
            mutate(case)
            raised = False
            try:
                hosted_mod.validate_wire_receipt(
                    "hosted-14-single-source-failure",
                    case,
                    "single_source_failure_correlated",
                )
            except ValueError:
                raised = True
            assert raised

    def test_single_source_failure_ignores_unrelated_trailing_receipts(self):
        base = self._receipt_for("single_source_failure_correlated")
        unrelated = {
            "seq": 99,
            "request_id": "unrelated-probe",
            "outcome": "accepted",
            "grpc_code": "OK",
            "mode": "PAUSED",
            "sources": [],
            "fake_calls": [],
        }
        with_trailing = json.loads(json.dumps(base))
        with_trailing["healthyControl"]["ownerReceipts"].append(unrelated)
        with_trailing["singleSourceFailure"]["ownerReceipts"].append(unrelated)
        summary = hosted_mod.validate_wire_receipt(
            "hosted-14-single-source-failure",
            with_trailing,
            "single_source_failure_correlated",
        )
        assert "fictional/second fake failed" in summary

        masked = json.loads(json.dumps(base))
        valid_extra = json.loads(
            json.dumps(masked["singleSourceFailure"]["ownerReceipts"][0])
        )
        valid_extra.update(seq=99, request_id="unrelated-probe")
        masked["singleSourceFailure"]["ownerReceipts"][0]["fake_calls"][1][
            "outcome"
        ] = "ok"
        masked["singleSourceFailure"]["ownerReceipts"].append(valid_extra)
        raised = False
        try:
            hosted_mod.validate_wire_receipt(
                "hosted-14-single-source-failure",
                masked,
                "single_source_failure_correlated",
            )
        except ValueError:
            raised = True
        assert raised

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
        url = "https://example.invalid/runs/1"
        m1 = hosted_mod.verify_hosted_archive(
            archive, d1, str(self.decoder), str(self.media), "5b2bf197", run_url=url
        )
        m2 = hosted_mod.verify_hosted_archive(
            archive, d2, str(self.decoder), str(self.media), "5b2bf197", run_url=url
        )
        assert m1 == m2
        assert (d1 / "hosted-manifest.json").read_bytes() == (
            d2 / "hosted-manifest.json"
        ).read_bytes()
        assert (d1 / "hosted-evidence-comment.md").read_bytes() == (
            d2 / "hosted-evidence-comment.md"
        ).read_bytes()
        assert list(d1.glob("*.mp4")) == []
        assert all(
            "mp4_file" not in r
            and r["video_file"].endswith(".webm")
            and r["gif_file"].endswith(".gif")
            for r in m1["recordings"]
        )
        comment_text = (d1 / "hosted-evidence-comment.md").read_text(encoding="utf-8")
        assert "hosted-15-control-missing-malformed.webm" in comment_text

    def test_control_fail_closed_phases_rejects_shared_receipt_or_wrong_mode(self):
        base = self._receipt_for("control_fail_closed_phases")
        summary = hosted_mod.validate_wire_receipt(
            "hosted-15", base, "control_fail_closed_phases"
        )
        assert "malformed-receipts.jsonl" in summary
        for mutate in (
            lambda d: d.update(
                openGapOwner="specs/002-single-worker-batch-pilot/spec.md"
            ),
            lambda d: d["phases"]["malformed"].update(
                receiptFile="missing-receipts.jsonl"
            ),
            lambda d: d["phases"]["malformed"]["ownerReceipts"][0].update(
                mode="PAUSED"
            ),
            lambda d: d["phases"].pop("positive_released"),
        ):
            case = json.loads(json.dumps(base))
            mutate(case)
            raised = False
            try:
                hosted_mod.validate_wire_receipt(
                    "hosted-15", case, "control_fail_closed_phases"
                )
            except ValueError:
                raised = True
            assert raised

    def _extract_ci_summary_script(self) -> str:
        ci_path = HERE.parent.parent / ".github" / "workflows" / "ci.yml"
        lines = ci_path.read_text(encoding="utf-8").splitlines()
        marker = "- name: Link recordings in the run summary"
        start = next((i for i, line in enumerate(lines) if marker in line), -1)
        assert start >= 0, f"missing step {marker!r} in {ci_path}"
        run_idx = next(
            (i for i in range(start + 1, len(lines)) if lines[i].strip() == "run: |"),
            -1,
        )
        assert run_idx > start, "missing run: | block for summary step"
        indent = len(lines[run_idx + 1]) - len(lines[run_idx + 1].lstrip(" "))
        script_lines = []
        for line in lines[run_idx + 1 :]:
            if line and not line.startswith(" " * indent):
                break
            script_lines.append(line[indent:] if len(line) >= indent else "")
        script = "\n".join(script_lines)
        assert script.strip()
        return script

    def _run_ci_summary_step(self, github_sha: str, pr_head_sha: str) -> str:
        demo_out = self.root / f"demo-{github_sha}-{pr_head_sha or 'none'}"
        (demo_out / "film-scenes").mkdir(parents=True, exist_ok=True)
        (demo_out / "hosted").mkdir(parents=True, exist_ok=True)
        (demo_out / "demo-evidence-comment.md").write_text(
            "demo-evidence\n", encoding="utf-8"
        )
        (demo_out / "feature-scene-map.md").write_text(
            "feature-map\n", encoding="utf-8"
        )
        (demo_out / "film-scenes" / "demo-evidence-comment.md").write_text(
            "film-evidence\n", encoding="utf-8"
        )
        (demo_out / "hosted" / "hosted-evidence-comment.md").write_text(
            "hosted-evidence\n", encoding="utf-8"
        )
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
        subprocess.run(
            ["bash", "-euo", "pipefail", "-c", self._extract_ci_summary_script()],
            env=env,
            check=True,
        )
        return summary_file.read_text(encoding="utf-8")

    def test_ci_run_summary_distinguishes_merge_commit_from_pr_head(self):
        base = "https://github.com/selamy-labs/software-factory-engine/commit"
        pr_summary = self._run_ci_summary_step("merge1111", "head2222")
        assert "Tested PR head" not in pr_summary
        assert f"[Tested merge commit]({base}/merge1111)" in pr_summary
        expected_head = (
            "Triggering PR head (tested via merge commit `merge1111`, "
            f"not standalone): [`head2222`]({base}/head2222)"
        )
        assert expected_head in pr_summary
        assert "hosted-evidence" in pr_summary

        push_summary = self._run_ci_summary_step("main3333", "")
        assert f"[Tested revision]({base}/main3333)" in push_summary
        assert "Tested merge commit" not in push_summary
        assert "Triggering PR head" not in push_summary
        assert "Tested PR head" not in push_summary

        exact_head_summary = self._run_ci_summary_step("head2222", "head2222")
        assert f"[Tested revision]({base}/head2222)" in exact_head_summary
        assert "Tested merge commit" not in exact_head_summary
        assert "Triggering PR head" not in exact_head_summary

if __name__ == "__main__":
    unittest.main()
