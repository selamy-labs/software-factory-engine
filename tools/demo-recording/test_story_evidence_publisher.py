"""Focused tests for the untrusted story evidence boundary."""

import copy
import hashlib
import json
from pathlib import Path
import tempfile
import unittest

import comment_renderer
import evidence_schema
from pack_recordings import pack


class EvidenceTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        webm, gif = b"\x1a\x45\xdf\xa3video", b"GIF89aanimation"
        (self.root / "story.webm").write_bytes(webm)
        (self.root / "story.gif").write_bytes(gif)
        self.evidence = {"schema_version": "v1", "repo": "example/project", "pr_number": 7, "pr_head_sha": "a" * 40, "tested_sha": "b" * 40, "run_id": "123", "run_attempt": 1, "run_started_at": "2026-11-29T10:00:00Z", "ci_passed": True, "stories": [{"id": "one", "title": "Story", "issue_or_spec": "Spec 1", "status": "verified", "webm": "story.webm", "gif": "story.gif", "webm_sha256": hashlib.sha256(webm).hexdigest(), "gif_sha256": hashlib.sha256(gif).hexdigest(), "bright_ratio": 0.25, "frames": 20, "transport_receipt": ""}]}


    def test_verified_story_requires_the_recorders_full_video_floor(self):
        for frames, ratio in ((3, 1.0), (90, 0.004)):
            claim = copy.deepcopy(self.evidence)
            claim["stories"][0].update(frames=frames, bright_ratio=ratio)
            with self.subTest(frames=frames, ratio=ratio), self.assertRaisesRegex(ValueError, "verified media floor"):
                evidence_schema.validate(claim, self.root)

    def test_package_rejects_stale_recording_and_preserves_gaps(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "source"
            (source / "hosted").mkdir(parents=True)
            video, gif = b"\x1a\x45\xdf\xa3clip", b"GIF89apreview"
            (source / "one.webm").write_bytes(video)
            (source / "one.gif").write_bytes(gif)
            row = dict(scenario="one", visible_outcome="Open the board", video_file="one.webm",
                       gif_file="one.gif", video_sha256=hashlib.sha256(video).hexdigest(),
                       gif_sha256=hashlib.sha256(gif).hexdigest(), frames=20, bright_ratio=0.75)
            identity = {k: v for k, v in self.evidence.items() if k not in {"stories", "run_started_at", "ci_passed"}}
            manifest = {"commit": identity["tested_sha"], "recordings": [row]}
            (source / "manifest.json").write_text(json.dumps(manifest))
            gap_manifest = {"commit": identity["tested_sha"], "recordings": [
                dict(scenario="two", visible_outcome="Observe recovery", status="open_gap_verified_fixture")]}
            (source / "hosted/hosted-manifest.json").write_text(json.dumps(gap_manifest))
            output = root / "output"
            pack(source, output, identity)
            data = evidence_schema.load(output / "evidence.json", output)
            self.assertEqual(["verified", "missing"], [s["status"] for s in data["stories"]])
            self.assertEqual(video, (output / "one.webm").read_bytes())
            with self.assertRaisesRegex(ValueError, "wrong or empty"):
                pack(source, root / "stale", dict(identity, tested_sha="0" * 40))

    def test_valid_media_and_immutable_render(self):
        evidence_schema.validate(self.evidence, self.root)
        body = comment_renderer.render(self.evidence, "c" * 40, "a" * 40, run_started_at="2026-11-29T10:00:00Z", conclusion="success")
        self.assertIn("/blob/" + "c" * 40 + "/runs/123-1/story.gif?raw=true", body)
        self.assertIn("Tested merge SHA", body)
        self.assertEqual(comment_renderer.metadata(body)["run_id"], "123")

    def test_optional_producer_claims_and_native_metadata(self):
        del self.evidence["run_started_at"]
        del self.evidence["ci_passed"]
        evidence_schema.validate(self.evidence, self.root)
        body = comment_renderer.render(self.evidence, "c" * 40, "a" * 40, run_started_at="2026-11-29T11:00:00Z", conclusion="success")
        self.assertEqual(comment_renderer.metadata(body)["run_started_at"], "2026-11-29T11:00:00Z")
        self.assertIn("CI result:** success", body)

    def test_native_metadata_overrides_producer_claims(self):
        self.evidence["run_started_at"] = "2001-01-01T00:00:00Z"
        self.evidence["ci_passed"] = False
        body = comment_renderer.render(self.evidence, "c" * 40, "a" * 40, run_started_at="2026-11-29T11:00:00Z", conclusion="success")
        self.assertEqual(comment_renderer.metadata(body)["run_started_at"], "2026-11-29T11:00:00Z")
        self.assertNotIn("2001-01-01", body)
        with self.assertRaises(ValueError):
            comment_renderer.render(self.evidence, "c" * 40, "a" * 40, run_started_at="2026-11-29T11:00:00Z", conclusion="failure")

    def test_rejects_bad_paths_magic_digests_and_symlinks(self):
        for name in ("../story.gif", "dir/story.gif", "story.gif?raw=true"):
            candidate = copy.deepcopy(self.evidence)
            candidate["stories"][0]["gif"] = name
            with self.subTest(name=name), self.assertRaises(ValueError):
                evidence_schema.validate(candidate, self.root)
        (self.root / "story.gif").write_bytes(b"invalid")
        with self.assertRaises(ValueError):
            evidence_schema.validate(self.evidence, self.root)
        (self.root / "story.gif").unlink()
        (self.root / "story.gif").symlink_to(self.root / "story.webm")
        with self.assertRaises(OSError):
            evidence_schema.validate(self.evidence, self.root)

    def test_rejects_stale_or_replayed_run_and_stale_head(self):
        body = comment_renderer.render(self.evidence, "c" * 40, "a" * 40, run_started_at="2026-11-29T10:00:00Z", conclusion="success")
        with self.assertRaises(ValueError):
            comment_renderer.render(self.evidence, "c" * 40, "a" * 40, body, run_started_at="2026-11-29T10:00:00Z", conclusion="success")
        with self.assertRaises(ValueError):
            comment_renderer.render(self.evidence, "c" * 40, "d" * 40, run_started_at="2026-11-29T10:00:00Z", conclusion="success")

    def test_failed_story_never_renders_media(self):
        story = self.evidence["stories"][0]
        story.update(status="failed", webm="", gif="", webm_sha256="", gif_sha256="")
        evidence_schema.validate(self.evidence, self.root)
        body = comment_renderer.render(self.evidence, "c" * 40, "a" * 40, run_started_at="2026-11-29T10:00:00Z", conclusion="success")
        self.assertIn("**failed**", body)
        self.assertNotIn("![", body)

    def test_duplicate_json_fields_rejected(self):
        path = self.root / "evidence.json"
        path.write_text('{"repo":"one","repo":"two"}', encoding="utf-8")
        with self.assertRaises(ValueError):
            evidence_schema.load(path, self.root)


if __name__ == "__main__":
    unittest.main()
