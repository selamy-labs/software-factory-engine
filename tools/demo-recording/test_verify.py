"""Unit tests for tools/demo-recording/verify.py and export_board.py."""
import importlib.util
import json
import os
from pathlib import Path
import struct
import sys
import tempfile
import unittest
import zlib

HERE = Path(__file__).resolve().parent


def load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


verify_mod = load_module("verify_mod", HERE / "verify.py")
editorial_mod = load_module("editorial_mod", HERE / "editorial.py")


class RenderCommentTests(unittest.TestCase):
    def test_gifs_are_images_not_inline_code(self):
        manifest = {
            "commit": "abc",
            "recordings": [{"file": "demo.webm", "video_file": "demo.webm", "scenario": "demo", "visible_outcome": "ok", "backend": "fake", "bright_ratio_fixed": "0.5", "frames": 20, "gif_file": "demo.gif"}],
            "chapters": [{"id": "intro", "title": "Intro", "timestamp_range": "0:00", "gif_file": "intro.gif"}],
        }
        comment = verify_mod.render_comment(manifest)
        self.assertIn("| ![demo](demo.gif) (`demo.gif`) |", comment)
        self.assertIn("| ![intro](chapters/intro.gif) (`chapters/intro.gif`) |", comment)

FAKE_DECODER_SCRIPT = """#!/usr/bin/env python3
import pathlib, struct, sys, zlib

def png_chunk(tag, payload):
    crc = zlib.crc32(tag + payload) & 0xffffffff
    return struct.pack(">I", len(payload)) + tag + payload + struct.pack(">I", crc)

def write_gray_png(path, lum, w=8, h=8):
    ihdr = struct.pack(">IIBBBBB", w, h, 8, 0, 0, 0, 0)
    raw = b"".join(b"\\x00" + bytes([lum] * w) for _ in range(h))
    data = b"\\x89PNG\\r\\n\\x1a\\n" + png_chunk(b"IHDR", ihdr) + png_chunk(b"IDAT", zlib.compress(raw)) + png_chunk(b"IEND", b"")
    pathlib.Path(path).write_bytes(data)

args = sys.argv[1:]
out = args[-1]
if out == "/dev/null":
    sys.exit(0)
if out.endswith(".webm"):
    pathlib.Path(out).write_bytes(b"WEBM_VP9_FAKE")
    sys.exit(0)
if "%06d.png" in out:
    lum = 190 if "gray" in out else 200
    for i in range(1, 25):
        write_gray_png(out % i, lum)
    sys.exit(0)
sys.exit(1)
"""


def find_media_binary() -> str:
    env_tool = os.environ.get("MEDIA_TOOL", "")
    if env_tool and Path(env_tool).is_file():
        return str(Path(env_tool).resolve())
    candidate = Path("tools/demo-recording/media/media_/media")
    if candidate.is_file():
        return str(candidate.resolve())
    for p in Path(".").rglob("media"):
        if p.is_file() and p.parent.name == "media_":
            return str(p.resolve())
    raise FileNotFoundError("Unable to locate built //tools/demo-recording/media binary")


class VerifyRecordingTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="factory-verify-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.decoder = self.root / "ffmpeg-fake"
        self.decoder.write_text(FAKE_DECODER_SCRIPT, encoding="utf-8")
        self.decoder.chmod(0o700)
        self.media_tool = find_media_binary()

    def test_verify_emits_gifs_bright_ratios_and_preserves_prior_revisions(self):
        demo_dir = self.root / "demo"
        demo_dir.mkdir()
        (demo_dir / "board-paused.webm").write_bytes(b"fake-webm")
        cast_lines = [
            json.dumps({"version": 2, "width": 40, "height": 10}),
            json.dumps([0.01, "o", "$ factoryctl status\r\n[exit 0]\r\n"]),
            json.dumps([10.5, "o", ""]),
        ]
        (demo_dir / "cli.cast").write_text("\n".join(cast_lines) + "\n", encoding="utf-8")
        prior = self.root / "prior.md"
        prior.write_text("<!-- factory-demo-evidence -->\n### Earlier SHA `deadbeef`\n", encoding="utf-8")

        manifest = verify_mod.verify_directory(
            demo_dir,
            str(self.decoder),
            self.media_tool,
            ["board-paused.webm", "cli.cast"],
            "abcdef123456",
            run_url="https://github.com/selamy-labs/software-factory-engine/actions/runs/999",
            artifact_url="https://github.com/selamy-labs/software-factory-engine/actions/runs/999/artifacts/1",
            prior_evidence_path=prior,
        )

        self.assertEqual(len(manifest["recordings"]), 2)
        for rec in manifest["recordings"]:
            self.assertEqual(rec["bright_ratio_fixed"], "1.0000")
            self.assertGreaterEqual(rec["frames"], 20)
            self.assertTrue((demo_dir / rec["gif_file"]).is_file())
            self.assertTrue((demo_dir / rec["video_file"]).is_file())
        comment = (demo_dir / "demo-evidence-comment.md").read_text(encoding="utf-8")
        assert (
            manifest["commit_url"]
            == "https://github.com/selamy-labs/software-factory-engine/commit/abcdef123456"
        )
        link = (
            "[`abcdef123456`]"
            "(https://github.com/selamy-labs/software-factory-engine/commit/abcdef123456)"
        )
        self.assertIn(link, comment)
        self.assertIn("1.0000", comment)
        self.assertIn("![board-paused](board-paused.gif)", comment)
        self.assertIn("![cli](cli.gif)", comment)
        self.assertIn("https://github.com/selamy-labs/software-factory-engine/actions/runs/999", comment)
        self.assertIn("Earlier SHA `deadbeef`", comment)

    def test_verify_fails_on_unsupported_or_missing_files(self):
        demo_dir = self.root / "demo"
        demo_dir.mkdir()
        (demo_dir / "bad.mp4").write_bytes(b"bad")
        with self.assertRaises(ValueError):
            verify_mod.verify_directory(demo_dir, str(self.decoder), self.media_tool, ["missing.webm"], "abc")
        with self.assertRaises(ValueError):
            verify_mod.verify_directory(demo_dir, str(self.decoder), self.media_tool, ["bad.mp4"], "abc")

    def test_editorial_builds_app_walkthroughs_full_cut_chapter_gifs_and_feature_map(self):
        demo_dir = self.root / "demo"
        film_dir = demo_dir / "film-scenes"
        film_dir.mkdir(parents=True)
        for name in ("board-paused", "board-denied", "board-mobile", "board-outage"):
            (demo_dir / f"{name}.webm").write_bytes(b"fake-webm")
        for clip in (
            "film-signin", "film-populated-paused", "board-walkthrough-desktop",
            "film-released-readonly", "film-tablet-grid", "board-walkthrough-phone",
        ):
            (film_dir / f"{clip}.webm").write_bytes(b"fake-film-webm")

        cast_lines = [
            json.dumps({"version": 2, "width": 80, "height": 20}),
            json.dumps([0.01, "o", "$ factoryctl status\r\n[exit 0]\r\n"]),
            json.dumps([4.0, "o", "$ factoryctl submit\r\nOUTCOME_ADMITTED\r\n[exit 0]\r\n"]),
            json.dumps([8.0, "o", "$ factoryctl result\r\ncontent\r\n[exit 0]\r\n"]),
            json.dumps([12.0, "o", "OUTCOME_SEMANTIC_FAILURE\r\n[exit 0]\r\n"]),
            json.dumps([16.0, "o", ""]),
        ]
        (demo_dir / "cli.cast").write_text("\n".join(cast_lines) + "\n", encoding="utf-8")
        cli_chapters = {
            "chapters": [
                {"id": "chapter-cli-guardrails", "title": "Ch1 Auth", "badge": "CLI", "role_handoff": "Op -> Core", "caption": "Auth guard", "features": ["002-Local-Pilot-Auth"], "start_sec": 0.0, "end_sec": 4.0},
                {"id": "chapter-cli-admission", "title": "Ch2 Admit", "badge": "CLI", "role_handoff": "Op -> Intake", "caption": "Admit", "features": ["002-Local-Pilot-Admit"], "start_sec": 4.0, "end_sec": 8.0},
                {"id": "chapter-cli-artifacts", "title": "Ch3 Artifacts", "badge": "CLI", "role_handoff": "Worker -> Op", "caption": "Artifacts", "features": ["002-Local-Pilot-Result"], "start_sec": 8.0, "end_sec": 12.0},
                {"id": "chapter-cli-failure-recovery", "title": "Ch4 Recovery", "badge": "CLI", "role_handoff": "Fail -> Recover", "caption": "Recovery", "features": ["002-Local-Pilot-Failure"], "start_sec": 12.0, "end_sec": 16.0},
            ],
        }
        (demo_dir / "cli-chapters.json").write_text(json.dumps(cli_chapters) + "\n", encoding="utf-8")

        manifest = editorial_mod.build_editorial_suite(
            demo_dir,
            str(self.decoder),
            self.media_tool,
            "fedcba987654",
            run_url="https://github.com/selamy-labs/software-factory-engine/actions/runs/777",
            min_gif_frames=2,
            width=640,
            height=360,
        )

        scenarios = {rec["scenario"] for rec in manifest["recordings"]}
        self.assertTrue({"cli-walkthrough", "board-walkthrough", "software-factory-walkthrough"}.issubset(scenarios))
        self.assertGreaterEqual(len(manifest["chapters"]), 11)
        for ch in manifest["chapters"]:
            self.assertTrue((demo_dir / "chapters" / ch["gif_file"]).is_file(), ch)

        fmap = (demo_dir / "feature-scene-map.md").read_text(encoding="utf-8")
        comment = (demo_dir / "demo-evidence-comment.md").read_text(encoding="utf-8")
        for token in ("001-US2", "002-Local-Pilot-Failure", "002-US5", "003-US1..3", "004-AS6", "004-A03", "specs/002-single-worker-batch-pilot/spec.md", "Runtime controls require an operator deployment policy", "[`fedcba987654`](https://github.com/selamy-labs/software-factory-engine/commit/fedcba987654)"):
            self.assertIn(token, fmap)
        self.assertIn("feature-scene-map.md", comment)
        self.assertIn("software-factory-walkthrough.gif", comment)
        self.assertIn("Individual Walkthrough Chapters & Previews", comment)


if __name__ == "__main__":
    unittest.main()
