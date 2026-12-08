import copy
import datetime
import hashlib
import io
import json
import unittest
import warnings
import zipfile
from urllib.error import HTTPError

import app_run
import app_writer
from publish_recording import arguments, run


class TrustedInvocationTest(unittest.TestCase):
    def setUp(self):
        self.args = arguments(["--repo", "example/widgets", "--app-slug", "example-publisher", "--app-id", "123", "--pr", "4", "--run", "5",
                               "--attempt", "2", "--workflow-id", "6", "--required-workflow-id", "17", "--required-workflow-id", "18", "--artifact", "story-evidence-2",
                               "--prefix", "receipt", "--checkout", "merge"])

    def test_binds_the_native_result_and_cleans_the_extraction(self):
        credential = "ephemeral-test-value"
        bound = {}
        evidence = {"stories": [], "tested_sha": "b" * 40}
        verified = []

        class API:
            def verify_bot(_, slug, app_id):
                self.assertEqual((slug, app_id), ("example-publisher", 123))

        api_client = API()

        def make_api(value):
            self.assertEqual(value, credential)
            return api_client

        def load(api, **kw):
            self.assertIs(api, api_client)
            self.assertEqual(kw["repo"], "example/widgets")
            self.assertEqual(kw["workflow_id"], 6)
            self.assertEqual(kw["required_workflow_ids"], (17, 18))
            kw["gate_versions"].update({"17": [21, 2], "18": [507, 1]})
            self.assertEqual(kw["checkout_mode"], "merge")
            self.assertEqual(kw["artifact_name"], "story-evidence-2")
            self.assertEqual(kw["evidence_prefix"], "receipt")
            bound["path"] = kw["destination"]
            (bound["path"] / "sample").write_text("media")
            return evidence, "2026-01-01T00:00:00Z", "a" * 40, "success"

        def verify(api, **kw):
            assert api is api_client
            verified.append(kw)

        def publish(api, repo, pr, payload, directory, **kw):
            self.assertEqual((api, repo, pr, payload), (api_client, "example/widgets", 4, evidence))
            self.assertEqual((directory / "sample").read_text(), "media")
            freshness_check = kw.pop("freshness_check")
            self.assertEqual(kw, dict(app_id=123, run_created_at="2026-01-01T00:00:00Z",
                                      current_head="a" * 40, conclusion="success", gate_versions={"17": [21, 2], "18": [507, 1]}))
            freshness_check()
            return {"comment_id": 9}

        result = run(
            self.args,
            io.StringIO(credential),
            make_api=make_api,
            load_run=load,
            publish=publish,
            verify_current=verify,
        )
        self.assertEqual(result, {"comment_id": 9})
        assert verified == [
            dict(
                repo="example/widgets",
                pr_number=4,
                run_id=5,
                attempt=2,
                workflow_id=6,
                checkout_mode="merge",
                required_workflow_ids=(17, 18),
                expected_head="a" * 40,
                expected_tested="b" * 40,
                expected_conclusion="success",
                expected_gate_versions={"17": [21, 2], "18": [507, 1]},
            )
        ]
        self.assertFalse(bound["path"].exists())

    def test_bad_credential_never_reaches_api(self):
        for value in ("", "value\n", "x" * 8193):
            with self.subTest(length=len(value)), self.assertRaises(ValueError):
                run(
                    self.args,
                    io.StringIO(value),
                    make_api=self.fail,
                    load_run=self.fail,
                    publish=self.fail,
                    verify_current=self.fail,
                )


class _EndToEndGitHub:
    repo = "/repos/example/widgets"
    bot_user_id = 77

    def __init__(self, on_reserve=None):
        self.head, self.base, self.merge = "a" * 40, "b" * 40, "c" * 40
        self.server_time = 1_735_000_000
        self.tip, self.objects, self.committed_at, self.comments = None, {}, {}, []
        self.on_reserve, self.reserved_once = on_reserve, False
        repository = dict(full_name="example/widgets", id=73, default_branch="main")
        self.pr = dict(
            id=80,
            number=4,
            state="open",
            merge_commit_sha=self.merge,
            base=dict(repo=repository, sha=self.base),
            head=dict(repo=repository, sha=self.head),
        )
        self.commits = {
            self.merge: dict(
                sha=self.merge,
                parents=[dict(sha=self.base), dict(sha=self.head)],
            )
        }
        self.run = dict(
            id=5,
            path=".github/workflows/ci.yml",
            run_attempt=2,
            workflow_id=6,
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
        self.latest, self.producer_rows = {"id": 5, "run_attempt": 2}, [self.run]
        self.gate = copy.deepcopy(self.run)
        self.gate.update(id=21, workflow_id=17, path=".github/workflows/quality.yml")
        self.gate_rows = [self.gate]
        webm, gif = b"\x1a\x45\xdf\xa3example", b"GIF89aexample"
        story = dict(
            id="save",
            title="Save",
            issue_or_spec="#1",
            status="verified",
            webm="save.webm",
            gif="save.gif",
            webm_sha256=hashlib.sha256(webm).hexdigest(),
            gif_sha256=hashlib.sha256(gif).hexdigest(),
            bright_ratio=0.7,
            frames=30,
            transport_receipt="grpc",
        )
        evidence = dict(
            schema_version="v1",
            repo="example/widgets",
            pr_number=4,
            pr_head_sha=self.head,
            tested_sha=self.merge,
            run_id="5",
            run_attempt=2,
            stories=[story],
        )
        buf = io.BytesIO()
        entries = (
            ("receipt/evidence.json", json.dumps(evidence)),
            ("receipt/save.webm", webm),
            ("receipt/save.gif", gif),
        )
        with warnings.catch_warnings(), zipfile.ZipFile(buf, "w") as archive:
            warnings.simplefilter("ignore", UserWarning)
            for name, data in entries:
                archive.writestr(name, data)
        self.zip_bytes = buf.getvalue()
        self.item = dict(
            id=19,
            name="story-evidence-2",
            created_at="2026-01-02T01:20:00Z",
            expired=False,
            size_in_bytes=len(self.zip_bytes),
            digest="sha256:" + hashlib.sha256(self.zip_bytes).hexdigest(),
            workflow_run=dict(
                id=5,
                head_sha=self.head,
                repository_id=73,
                head_repository_id=73,
            ),
        )

    def verify_bot(self, slug, app_id):
        assert (slug, app_id) == ("example-publisher", 123)
        return self.bot_user_id

    def pages(self, path):
        if path == self.repo + "/issues/4/comments?per_page=100":
            return list(self.comments)
        p_path = (
            self.repo + "/actions/workflows/6/runs?event=pull_request&head_sha="
            + self.head
        )
        if path == p_path:
            return list(self.producer_rows)
        g_path = (
            self.repo + "/actions/workflows/17/runs?event=pull_request&head_sha="
            + self.head
        )
        if path == g_path:
            return list(self.gate_rows)
        assert path == self.repo + "/actions/runs/5/artifacts"
        return [self.item]

    def download(self, path, output):
        assert path == self.repo + "/actions/artifacts/19/zip"
        output.write(self.zip_bytes)
        return len(self.zip_bytes), self.item["digest"]

    def _get(self, sub):
        if "/contents/" in sub:
            rel = sub.split("/contents/")[1].split("?")[0]
            return dict(type="file", path=rel, sha="e" * 40)
        static = {
            "/pulls/4": self.pr,
            "/actions/runs/5": self.latest,
            "/actions/runs/5/attempts/2": self.run,
            "/actions/runs/21": self.gate,
        }
        if sub in static:
            return copy.deepcopy(static[sub])
        if sub.startswith("/actions/runs/21/attempts/"):
            assert int(sub.rsplit("/", 1)[1]) == self.gate["run_attempt"]
            return copy.deepcopy(self.gate)
        if sub.startswith("/git/commits/"):
            sha = sub.rsplit("/", 1)[1]
            if sha in self.commits:
                return copy.deepcopy(self.commits[sha])
            data = self.objects[sha]
            date = datetime.datetime.fromtimestamp(
                self.committed_at[sha], datetime.UTC
            ).isoformat()
            return {
                **data,
                "committer": {"date": date},
                "tree": {"sha": data["tree"]},
                "parents": [{"sha": p} for p in data["parents"]],
            }
        if sub.startswith("/git/ref/"):
            if self.tip is None:
                raise HTTPError(sub, 404, "unknown ref", {}, None)
            return {"object": {"sha": self.tip}}
        raise AssertionError(("GET", sub))

    def request(self, method, path, payload=None):
        assert path.startswith(self.repo + "/")
        sub = path[len(self.repo) :]
        if method == "GET":
            return self._get(sub)
        if method == "POST" and sub in ("/git/commits", "/git/blobs", "/git/trees"):
            encoded = json.dumps(payload, sort_keys=True).encode()
            sha = hashlib.sha1(encoded).hexdigest()
            self.objects[sha] = payload
            self.committed_at.setdefault(sha, self.server_time)
            return {"sha": sha}
        if sub.startswith("/git/refs"):
            if method == "POST" and self.tip:
                raise HTTPError(sub, 422, "exists", {}, None)
            self.tip = payload["sha"]
            if self.on_reserve and not self.reserved_once:
                self.reserved_once = True
                self.on_reserve(self)
            return {"object": {"sha": self.tip}}
        if method == "POST" and sub == "/issues/4/comments":
            comment = {
                "id": 1,
                "performed_via_github_app": {"id": 123},
                "user": {"type": "Bot", "id": self.bot_user_id},
                **payload,
            }
            self.comments.append(comment)
            return comment
        raise AssertionError((method, sub))


class PreWriteRaceTest(unittest.TestCase):
    def setUp(self):
        self.args = arguments([
            "--repo", "example/widgets",
            "--app-slug", "example-publisher",
            "--app-id", "123",
            "--pr", "4",
            "--run", "5",
            "--attempt", "2",
            "--workflow-id", "6",
            "--required-workflow-id", "17",
            "--artifact", "story-evidence-2",
            "--prefix", "receipt",
            "--checkout", "merge",
        ])

    def _run_with(self, api):
        return run(
            self.args,
            io.StringIO("token"),
            make_api=lambda _: api,
            load_run=app_run.load_run,
            publish=app_writer.publish,
            verify_current=app_run.verify_current,
        )

    def _assert_aborts(self, on_reserve, pattern):
        api = _EndToEndGitHub(on_reserve=on_reserve)
        err = None
        try:
            self._run_with(api)
        except ValueError as exc:
            err = exc
        assert err is not None
        assert pattern in str(err)
        assert api.comments == []
        pub = app_writer._Publication(api, "example/widgets", 4, 123)
        assert pub.tip()[1]["phase"] == "idle"

    def test_publishes_when_pr_and_workflows_remain_current(self):
        api = _EndToEndGitHub()
        result = self._run_with(api)
        assert result["status"] == "published"
        assert len(api.comments) == 1

    def test_base_advance_after_merge_validation_aborts_before_comment(self):
        def advance_base(api):
            new_base, new_merge = "d" * 40, "f" * 40
            api.pr["base"]["sha"] = new_base
            api.pr["merge_commit_sha"] = new_merge
            api.commits[new_merge] = dict(
                sha=new_merge,
                parents=[dict(sha=new_base), dict(sha=api.head)],
            )

        self._assert_aborts(advance_base, "test merge changed")

    def test_newer_producer_attempt_aborts_before_comment(self):
        self._assert_aborts(
            lambda api: api.latest.update(run_attempt=3), "not the current attempt"
        )

    def test_newer_producer_run_aborts_before_comment(self):
        def start_newer_producer_run(api):
            newer = copy.deepcopy(api.run)
            newer.update(
                id=6,
                run_attempt=1,
                status="in_progress",
                conclusion=None,
                created_at="2026-01-03T01:00:00Z",
            )
            api.producer_rows.append(newer)

        self._assert_aborts(start_newer_producer_run, "newer recording workflow run")

    def test_newer_required_workflow_attempt_aborts_before_comment(self):
        self._assert_aborts(
            lambda api: api.gate.update(run_attempt=3),
            "required workflow run or attempt changed",
        )

    def test_in_progress_required_workflow_attempt_aborts_before_comment(self):
        self._assert_aborts(
            lambda api: api.gate.update(
                run_attempt=3, status="in_progress", conclusion=None
            ),
            "required workflow 17 run 21",
        )


if __name__ == "__main__":
    unittest.main()
