import copy
import hashlib
import io
import json
import stat
import tempfile
import unittest
import warnings
import zipfile
from pathlib import Path
from urllib import error

import app_run


def digest(data):
    return hashlib.sha256(data).hexdigest()


class Fixture:
    def __init__(self):
        self.head, self.base, self.merge = "a" * 40, "b" * 40, "c" * 40
        self.repo = "example/demo"
        self.expected_media = {
            "scene.webm": b"\x1a\x45\xdf\xa3test",
            "scene.gif": b"GIF89atest",
        }
        self.story = dict(
            id="scene",
            title="Save",
            issue_or_spec="#8",
            status="verified",
            webm="scene.webm",
            gif="scene.gif",
            webm_sha256=digest(self.expected_media["scene.webm"]),
            gif_sha256=digest(self.expected_media["scene.gif"]),
            bright_ratio=0.5,
            frames=30,
            transport_receipt="synthetic call",
        )
        self.evidence = dict(
            schema_version="v1",
            repo=self.repo,
            pr_number=8,
            pr_head_sha=self.head,
            tested_sha=self.head,
            run_id="42",
            run_attempt=2,
            stories=[self.story],
        )
        repository = dict(full_name=self.repo, id=73, default_branch="main")
        self.pr = dict(
            id=80,
            number=8,
            state="open",
            merge_commit_sha=self.merge,
            base=dict(repo=repository, sha=self.base),
            head=dict(repo=repository, sha=self.head),
        )
        self.run = dict(
            id=42,
            path=".github/workflows/ci.yml",
            run_attempt=2,
            workflow_id=9,
            status="completed",
            conclusion="success",
            event="pull_request",
            repository=repository,
            head_repository=repository,
            head_sha=self.head,
            pull_requests=[copy.deepcopy(self.pr)],
            created_at="2026-01-01T01:00:00Z",
            run_started_at="2026-01-02T01:00:00Z",
            updated_at="2026-01-02T01:30:00Z",
        )
        self.latest = {"id": 42, "run_attempt": 2}
        self.commit = dict(
            sha=self.merge, parents=[dict(sha=self.base), dict(sha=self.head)]
        )
        self.gate = copy.deepcopy(self.run)
        self.gate.update(id=44, workflow_id=11, path=".github/workflows/quality.yml")
        self.gate_rows = [self.gate]
        self.producer_rows = [self.run]
        self.artifact_listed = False
        self.downloaded = False
        self.gate_blob = "e" * 40
        self.active_blob = "e" * 40
        self.item = dict(
            id=19,
            name="evidence-2",
            created_at="2026-01-02T01:20:00Z",
            expired=False,
            workflow_run=dict(
                id=42, head_sha=self.head, repository_id=73, head_repository_id=73
            ),
        )
        self.pack()

    def pack(self, extra=None):
        data = io.BytesIO()
        with warnings.catch_warnings(), zipfile.ZipFile(data, "w") as archive:
            warnings.simplefilter("ignore", UserWarning)
            archive.writestr("receipt.json", "{}")
            archive.writestr("bundle/evidence.json", json.dumps(self.evidence))
            for key, value in self.expected_media.items():
                archive.writestr("bundle/" + key, value)
            if extra:
                archive.writestr(extra, b"unrelated")
        self.data = data.getvalue()
        self.item.update(
            digest="sha256:" + digest(self.data), size_in_bytes=len(self.data)
        )

    def request(self, method, path, payload=None):
        assert method == "GET"
        if "/contents/" in path:
            file = path.split("/contents/")[1].split("?")[0]
            current_blob = (
                self.gate_blob if file.endswith("quality.yml") else self.active_blob
            )
            sha = "e" * 40 if path.endswith("ref=main") else current_blob
            return dict(type="file", path=file, sha=sha)
        return {
            "/pulls/8": self.pr,
            "/actions/runs/42": self.latest,
            "/actions/runs/44": self.gate,
            f"/actions/runs/44/attempts/{self.gate['run_attempt']}": self.gate,
            "/actions/runs/42/attempts/2": self.run,
            "/git/commits/" + self.merge: self.commit,
        }[path.removeprefix("/repos/example/demo")]

    def pages(self, path):
        if (
            path
            == "/repos/example/demo/actions/workflows/11/runs?event=pull_request&head_sha="
            + self.head
        ):
            return self.gate_rows
        if (
            path
            == "/repos/example/demo/actions/workflows/9/runs?event=pull_request&head_sha="
            + self.head
        ):
            return self.producer_rows
        assert path == "/repos/example/demo/actions/runs/42/artifacts"
        self.artifact_listed = True
        return [self.item] if self.item else []

    def download(self, path, output):
        assert path == "/repos/example/demo/actions/artifacts/19/zip"
        self.downloaded = True
        output.write(self.data)
        return len(self.data), "sha256:" + digest(self.data)


class NativeBindingTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.dest = Path(self.temp.name) / "bundle"
        self.fx = Fixture()

    def load(self, **overrides):
        args = dict(
            repo="example/demo",
            pr_number=8,
            run_id=42,
            attempt=2,
            workflow_id=9,
            artifact_name="evidence-2",
            evidence_prefix="bundle",
            destination=self.dest,
        )
        args.update(overrides)
        return app_run.load_run(self.fx, **args)

    def test_success_returns_immutable_run_time_and_only_named_files(self):
        self.dest.mkdir()
        evidence, created, head, conclusion = self.load()
        self.assertEqual(
            (created, head, conclusion),
            ("2026-01-01T01:00:00Z", self.fx.head, "success"),
        )
        self.assertEqual(evidence, self.fx.evidence)
        self.assertEqual(
            {p.name for p in self.dest.iterdir()},
            {"scene.gif", "scene.webm", "evidence.json"},
        )

    def test_merge_checkout_validates_commit_and_both_native_parents(self):
        self.fx.evidence["tested_sha"] = self.fx.merge
        self.fx.pack()
        with self.assertRaises(ValueError):
            self.load()
        self.fx.commit["parents"].reverse()
        with self.assertRaises(ValueError):
            self.load(checkout_mode="merge")
        self.fx.commit["parents"].reverse()
        self.assertEqual(
            self.load(checkout_mode="merge")[0]["tested_sha"], self.fx.merge
        )

    def test_completed_required_workflow_on_same_pr(self):
        self.assertEqual(self.load(required_workflow_ids=[11])[3], "success")

    def test_required_workflow_uses_latest_run_even_when_older_run_passed(self):
        older = dict(self.fx.gate, id=39, created_at="2025-12-01T00:00:00Z")
        self.fx.gate_rows = [older, self.fx.gate]
        self.fx.gate["conclusion"] = "failure"
        versions = {}
        proof, _, _, status = self.load(
            required_workflow_ids=[11], gate_versions=versions
        )
        self.assertEqual(
            (proof["stories"], status, versions), ([], "failure", {"11": [44, 2]})
        )
        self.assertFalse(self.fx.artifact_listed)
        self.assertFalse(self.fx.downloaded)

    def test_missing_stale_or_modified_required_workflow_blocks_publication(self):
        for change in (
            "missing",
            "head",
            "base",
            "event",
            "workflow",
            "ambiguous",
            "pending",
        ):
            with self.subTest(change=change):
                self.fx = Fixture()
                if change == "missing":
                    self.fx.gate_rows = []
                if change == "head":
                    self.fx.gate["head_sha"] = "f" * 40
                if change == "base":
                    self.fx.gate["pull_requests"][0]["base"]["sha"] = "f" * 40
                if change == "event":
                    self.fx.gate["event"] = "push"
                if change == "workflow":
                    self.fx.gate_blob = "a" * 40
                if change == "ambiguous":
                    self.fx.gate["pull_requests"] = []
                if change == "pending":
                    self.fx.gate["status"] = "in_progress"
                with self.assertRaises(ValueError):
                    self.load(required_workflow_ids=[11])
                self.assertFalse(self.dest.exists())

    def test_failed_producer_allows_missing_or_pending_required_workflow_for_stale_downgrade(
        self,
    ):
        for state in ("missing", "pending"):
            with self.subTest(state=state):
                self.fx = Fixture()
                self.fx.run["conclusion"] = "failure"
                if state == "missing":
                    self.fx.gate_rows = []
                else:
                    self.fx.gate["status"] = "in_progress"
                    self.fx.gate["conclusion"] = None
                versions = {"stale": [1, 1]}
                dest = Path(self.temp.name) / state
                proof, _, head, status = self.load(
                    destination=dest,
                    required_workflow_ids=[11],
                    gate_versions=versions,
                )
                self.assertEqual(
                    (proof["stories"], head, status, versions),
                    ([], self.fx.head, "failure", {}),
                )
                self.assertFalse(self.fx.artifact_listed)
                self.assertFalse(self.fx.downloaded)
                self.assertTrue((dest / "evidence.json").exists())

    def test_failed_producer_still_rejects_unbound_or_mismatched_pending_required_workflow(
        self,
    ):
        for change in ("unbound", "base", "workflow"):
            with self.subTest(change=change):
                self.fx = Fixture()
                self.fx.run["conclusion"] = "failure"
                self.fx.gate["status"] = "in_progress"
                self.fx.gate["conclusion"] = None
                if change == "unbound":
                    self.fx.gate["pull_requests"] = []
                if change == "base":
                    self.fx.gate["pull_requests"][0]["base"]["sha"] = "f" * 40
                if change == "workflow":
                    self.fx.gate_blob = "a" * 40
                with self.assertRaises(ValueError):
                    self.load(required_workflow_ids=[11])
                self.assertFalse(self.dest.exists())

    def test_native_failure_uses_only_verified_metadata(self):
        self.fx.run["conclusion"] = "failure"
        self.fx.evidence["stories"][0]["title"] = "untrusted title"
        self.fx.pack()
        proof, _, head, status = self.load()
        self.assertEqual(
            (proof["stories"], head, status), ([], self.fx.head, "failure")
        )
        self.assertFalse(self.fx.artifact_listed)
        self.assertFalse(self.fx.downloaded)
        self.assertNotIn("untrusted title", (self.dest / "evidence.json").read_text())

    def test_success_without_named_artifact_replaces_obsolete_evidence(self):
        self.fx.item = None
        proof, _, _, status = self.load()
        self.assertEqual((proof["stories"], status), ([], "success"))
        self.assertTrue(self.fx.artifact_listed)
        self.assertFalse(self.fx.downloaded)

    def test_verified_manifest_with_only_missing_stories_has_no_media(self):
        self.fx.story.update(
            status="missing",
            webm="",
            gif="",
            webm_sha256="",
            gif_sha256="",
            frames=0,
            bright_ratio=0.0,
        )
        self.fx.pack()
        proof, _, _, status = self.load()
        self.assertEqual(
            (proof["stories"][0]["status"], status), ("missing", "success")
        )
        self.assertEqual([file.name for file in self.dest.iterdir()], ["evidence.json"])

    def test_failed_run_cannot_issue_stale_notice_for_fork_or_changed_workflow(self):
        self.fx.run["conclusion"] = "failure"
        fork = dict(self.fx.pr["base"]["repo"], id=99)
        self.fx.pr["head"]["repo"] = fork
        self.fx.run["head_repository"] = fork
        self.fx.run["pull_requests"][0]["head"]["repo"] = fork
        with self.assertRaisesRegex(ValueError, "same-repository"):
            self.load()
        self.assertFalse(self.dest.exists())
        self.fx = Fixture()
        self.fx.run["conclusion"] = "failure"
        self.fx.active_blob = "d" * 40
        with self.assertRaisesRegex(ValueError, "workflow differs"):
            self.load()
        self.assertFalse(self.fx.artifact_listed)

    def test_older_producer_run_cannot_demote_newer_result(self):
        self.fx.run["conclusion"] = "failure"
        self.fx.producer_rows.append(
            dict(self.fx.run, id=90, created_at="2026-01-03T01:00:00Z")
        )
        with self.assertRaisesRegex(ValueError, "newer recording workflow run"):
            self.load()
        self.assertFalse(self.fx.artifact_listed)

    def test_base_advance_before_merge_refresh_blocks_publication(self):
        self.fx.pr["base"]["sha"] = "f" * 40
        err = None
        try:
            self.load(checkout_mode="merge")
        except ValueError as exc:
            err = exc
        assert err is not None
        assert "PR/head/base" in str(err)
        assert not self.dest.exists()

    def test_verify_current_rejects_stale_merge_or_newer_attempts(self):
        self.fx.evidence["tested_sha"] = self.fx.merge
        self.fx.pack()
        gate_versions = {}
        evidence, _, head, conclusion = self.load(
            checkout_mode="merge",
            required_workflow_ids=[11],
            gate_versions=gate_versions,
        )
        base_args = dict(
            repo=self.fx.repo,
            pr_number=8,
            run_id=42,
            attempt=2,
            workflow_id=9,
            checkout_mode="merge",
            required_workflow_ids=(11,),
            expected_head=head,
            expected_tested=evidence["tested_sha"],
            expected_conclusion=conclusion,
            expected_gate_versions=dict(gate_versions),
        )
        app_run.verify_current(self.fx, **base_args)

        for change in ("base", "producer_attempt", "gate_attempt", "gate_running"):
            with self.subTest(change=change):
                self.fx = Fixture()
                self.fx.evidence["tested_sha"] = self.fx.merge
                self.fx.pack()
                if change == "base":
                    new_base = "f" * 40
                    new_merge = "9" * 40
                    self.fx.pr["base"]["sha"] = new_base
                    self.fx.pr["merge_commit_sha"] = new_merge
                    self.fx.run["pull_requests"][0]["base"]["sha"] = new_base
                    self.fx.gate["pull_requests"][0]["base"]["sha"] = new_base
                    self.fx.commit = dict(
                        sha=new_merge,
                        parents=[dict(sha=new_base), dict(sha=self.fx.head)],
                    )
                    orig_request = self.fx.request

                    def req(
                        method, path, payload=None, _orig=orig_request, _nm=new_merge
                    ):
                        if path.endswith("/git/commits/" + _nm):
                            return self.fx.commit
                        return _orig(method, path, payload)

                    self.fx.request = req
                elif change == "producer_attempt":
                    self.fx.latest["run_attempt"] = 3
                elif change == "gate_attempt":
                    self.fx.gate["run_attempt"] = 3
                elif change == "gate_running":
                    self.fx.gate["run_attempt"] = 3
                    self.fx.gate["status"] = "in_progress"
                raised = False
                try:
                    app_run.verify_current(self.fx, **base_args)
                except ValueError:
                    raised = True
                assert raised, f"expected ValueError for change={change}"

    def test_missing_required_pr_link_is_explicit(self):
        self.fx.run["pull_requests"] = []
        with self.assertRaisesRegex(
            ValueError, "lacks an unambiguous native pull request"
        ):
            app_run._required_gates(
                self.fx, "/repos/" + self.fx.repo, self.fx.repo, 8, self.fx.run, [11]
            )

    def test_workflow_override_must_match_reviewed_blob(self):
        self.fx.active_blob = "d" * 40
        with self.assertRaisesRegex(ValueError, "workflow differs"):
            self.load()
        self.assertEqual(
            self.load(workflow_blob_sha=self.fx.active_blob)[2], self.fx.head
        )

    def test_fail_closed_on_wrong_run_attempt_artifact_or_pr(self):
        for target, key, value in (
            ("run", "conclusion", "unknown-native-value"),
            ("run", "workflow_id", 12),
            ("run", "event", "push"),
            ("run", "pull_requests", []),
            ("latest", "run_attempt", 3),
            ("item", "expired", True),
            ("item", "created_at", "2026-01-01T01:01:00Z"),
            ("item", "digest", "sha256:" + "0" * 64),
            ("pr", "state", "closed"),
        ):
            with self.subTest(key=key):
                self.fx = Fixture()
                getattr(self.fx, target)[key] = value
                with self.assertRaises(ValueError):
                    self.load()
                self.assertFalse(self.dest.exists())

    def test_rejects_untrusted_media_provenance(self):
        self.fx.evidence["tested_sha"] = "f" * 40
        self.fx.pack()
        with self.assertRaises(ValueError):
            self.load()
        self.fx.evidence["tested_sha"] = self.fx.head
        self.fx.story["gif_sha256"] = "0" * 64
        self.fx.pack()
        with self.assertRaises(ValueError):
            self.load()

    def test_rejects_duplicate_or_unsafe_archives_even_outside_prefix(self):
        symlink = zipfile.ZipInfo("link")
        symlink.external_attr = (stat.S_IFLNK | 0o777) << 16
        for name in ("bundle/evidence.json", "../outside", "/outside", symlink):
            with self.subTest(name=name):
                self.fx.pack(name)
                with self.assertRaises(ValueError):
                    self.load()
                self.assertFalse(self.dest.exists())


    def test_load_run_rejects_mismatched_merge_parents(self):
        self.fx.commit["parents"][0]["sha"] = "f" * 40
        with self.assertRaisesRegex(ValueError, "merge parents"):
            self.load(checkout_mode="merge")

    def test_load_run_returns_head_or_merge_tested_sha(self):
        self.dest.mkdir()
        ev_head, _, tested_as_head, _ = self.load(checkout_mode="head")
        self.assertEqual(tested_as_head, self.fx.head)
        self.assertEqual(ev_head["tested_sha"], self.fx.head)

class ClientTest(unittest.TestCase):
    def test_redirect_omits_token_and_refuses_external_hosts(self):
        api = app_run.GitHubAPI("test-installation-token")
        seen = []

        def open_response(req, timeout):
            seen.append(req)
            if len(seen) == 1:
                raise error.HTTPError(
                    req.full_url,
                    302,
                    "redirect",
                    {"Location": "https://fixtures.blob.core.windows.net/example"},
                    None,
                )
            return io.BytesIO(b"zip")

        api._open = open_response
        self.assertEqual(
            api.download("/repos/example/demo/actions/artifacts/19/zip", io.BytesIO()),
            (3, "sha256:" + digest(b"zip")),
        )
        self.assertIn("Authorization", seen[0].headers)
        self.assertNotIn("Authorization", seen[1].headers)
        for url in (
            "https://other.example/file",
            "http://fixtures.blob.core.windows.net/file",
        ):
            with self.assertRaises(ValueError):
                app_run._asset_url(url)

    def test_api_server_time_comes_from_github_date(self):
        api = app_run.GitHubAPI("test")

        def response(req, timeout):
            result = io.BytesIO(b"{}")
            result.headers = {"Date": "Sun, 06 Nov 1994 08:49:37 GMT"}
            return result

        api._open = response
        api.request("GET", "/repos/example/demo")
        self.assertEqual(api.server_time, 784111777)

    def test_pages_read_next_page_and_preserve_query(self):
        api = app_run.GitHubAPI("test")
        paths = []

        def respond(method, path):
            paths.append(path)
            return {"artifacts": [{}] * 100} if len(paths) == 1 else {"artifacts": [1]}

        api.request = respond
        self.assertEqual(
            len(list(api.pages("/repos/example/demo/actions/artifacts?name=a"))), 101
        )
        self.assertIn("page=2", paths[-1])
        self.assertIn("name=a", paths[-1])


if __name__ == "__main__":
    unittest.main()
