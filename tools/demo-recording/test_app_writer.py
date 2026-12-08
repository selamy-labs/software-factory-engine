"""Stateful GitHub Git/ref and comment contract tests for the App publisher."""

import base64
import datetime
import hashlib
import json
import tempfile
import threading
import unittest
from pathlib import Path
from urllib.error import HTTPError

import app_writer
import comment_renderer


def oid(value):
    return hashlib.sha1(json.dumps(value, sort_keys=True).encode()).hexdigest()


class GitHub:
    repo = "/repos/example/engine"
    bot_user_id = 77

    def __init__(self):
        self.head = "a" * 40
        self.merge = "b" * 40
        self.tip = None
        self.server_time = 1_735_000_000
        self.committed_at = {}
        self.last_comment_id = 0
        self.objects = {}
        self.comments = []
        self.lock = threading.Lock()
        self.creation_barrier = None
        self.lose_post_reply = False
        self.block_post = False
        self.fail_recheck = False
        self.fail_merge_recheck = False
        self.pr_checks = 0

    def pages(self, path):
        assert path == self.repo + "/issues/12/comments?per_page=100"
        with self.lock:
            return list(self.comments)

    def request(self, method, path, payload=None):
        assert path.startswith(self.repo + "/")
        path = path[len(self.repo):]
        if self.creation_barrier and method == "POST" and path == "/git/refs":
            self.creation_barrier.wait(timeout=5)
        with self.lock:
            return self._request(method, path, payload)

    def _get_pull_12(self):
        recheck_call = 2
        self.pr_checks += 1
        if self.fail_recheck and self.pr_checks == recheck_call:
            self.head = "c" * 40
        if self.fail_merge_recheck and self.pr_checks == recheck_call:
            self.merge = "d" * 40
        return {
            "head": {"sha": self.head},
            "merge_commit_sha": self.merge,
            "state": "open",
        }

    def _request(self, method, path, payload):
        if (method, path) == ("GET", "/pulls/12"):
            return self._get_pull_12()
        if path.startswith("/git/ref/"):
            assert path == "/git/ref/heads/demo-evidence/pr-12"
            if self.tip is None:
                raise HTTPError(path, 404, "unknown ref", {}, None)
            return {"object": {"sha": self.tip}}
        if method == "POST" and path in ("/git/commits", "/git/blobs", "/git/trees"):
            sha = oid(payload)
            self.objects[sha] = payload
            self.committed_at.setdefault(sha, self.server_time)
            return {"sha": sha}
        if path.startswith("/git/commits/") and method == "GET":
            sha = path.rsplit("/", 1)[1]
            data = self.objects[sha]
            date = datetime.datetime.fromtimestamp(self.committed_at[sha], datetime.timezone.utc).isoformat()
            return {**data, "committer": {"date": date}, "tree": {"sha": data["tree"]},
                    "parents": [{"sha": parent} for parent in data["parents"]]}
        if path.startswith("/git/refs"):
            proposed = payload["sha"]
            if method == "POST":
                assert payload["ref"] == "refs/heads/demo-evidence/pr-12"
                if self.tip:
                    raise HTTPError(path, 422, "exists", {}, None)
            else:
                assert method == "PATCH" and payload["force"] is False
                assert path == "/git/refs/heads/demo-evidence/pr-12"
                current = proposed
                while current != self.tip:
                    parents = self.objects[current]["parents"]
                    if not parents:
                        raise HTTPError(path, 422, "non fast-forward", {}, None)
                    current = parents[0]
            self.tip = proposed
            return {"object": {"sha": self.tip}}
        if method == "POST" and path == "/issues/12/comments":
            if self.block_post:
                raise TimeoutError("no acknowledgment")
            self.last_comment_id = max([self.last_comment_id] + [c["id"] for c in self.comments]) + 1
            comment = {"id": self.last_comment_id, "performed_via_github_app": {"id": 42},
                       "user": {"type": "Bot", "id": self.bot_user_id}, **payload}
            self.comments.append(comment)
            if self.lose_post_reply:
                self.lose_post_reply = False
                raise TimeoutError("response lost after commit")
            return comment
        if path.startswith("/issues/comments/"):
            found = [c for c in self.comments if c["id"] == int(path.rsplit("/", 1)[1])]
            if not found:
                raise HTTPError(path, 404, "comment deleted", {}, None)
            comment = found[0]
            if method == "GET":
                return comment
            assert method == "PATCH"
            assert comment["performed_via_github_app"]["id"] == 42
            comment.update(payload)
            return comment
        raise AssertionError((method, path))


class PublicationTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.api = GitHub()
        media = {"webm": b"\x1a\x45\xdf\xa3example", "gif": b"GIF89aexample"}
        self.story = dict(id="save", title="Save", issue_or_spec="#1", status="verified",
                          frames=30, bright_ratio=0.7, transport_receipt="grpc")
        for kind, data in media.items():
            name = "save." + kind
            (self.root / name).write_bytes(data)
            self.story[kind] = name
            self.story[kind + "_sha256"] = hashlib.sha256(data).hexdigest()

    def publish(
        self,
        run="100",
        attempt=1,
        start="2025-01-23T00:00:00Z",
        *,
        stories=None,
        conclusion="success",
        **options,
    ):
        gate_versions = options.pop("gate_versions", None)
        tested_sha = options.pop("tested_sha", None)
        freshness_check = options.pop("freshness_check", None)
        assert not options, f"unexpected options: {options}"
        e = dict(
            schema_version="v1",
            repo="example/engine",
            pr_number=12,
            pr_head_sha=self.api.head,
            tested_sha=self.api.merge if tested_sha is None else tested_sha,
            run_id=run,
            run_attempt=attempt,
            stories=[self.story] if stories is None else stories,
        )
        return app_writer.publish(
            self.api,
            "example/engine",
            12,
            e,
            self.root,
            app_id=42,
            run_created_at=start,
            current_head=self.api.head,
            conclusion=conclusion,
            gate_versions=gate_versions,
            freshness_check=freshness_check,
        )

    def test_failed_and_unfilmed_heads_demote_old_media_in_place(self):
        first = self.publish()
        previous = self.api.head
        self.api.head = "c" * 40
        gap = dict(self.story, status="failed", frames=0, bright_ratio=0, webm="", gif="",
                   webm_sha256="", gif_sha256="", transport_receipt="")
        failed = self.publish("101", stories=[gap], conclusion="failure")
        body = self.api.comments[0]["body"]
        self.assertEqual(failed["comment_id"], first["comment_id"])
        self.assertIn("No verified recording for this head", body)
        self.assertIn("**failed**", body)
        self.assertIn(previous, body)
        self.assertIn("Previous head", body)
        self.assertIn(f"/tree/{first['media_commit']}/runs/100-1", body)
        self.assertNotIn("Tested ", body)
        self.assertNotIn("![", body)
        self.api.head = "d" * 40
        missing = self.publish("102", stories=[dict(gap, status="missing")])
        body = self.api.comments[0]["body"]
        self.assertEqual(missing["comment_id"], first["comment_id"])
        self.assertEqual(len(self.api.comments), 1)
        self.assertIn("**missing**", body)
        self.assertIn("CI result:** success", body)
        self.assertIn(f"/tree/{first['media_commit']}/runs/100-1", body)
        self.assertNotIn("![", body)

    def test_auxiliary_gate_attempt_changes_the_same_producer_comment(self):
        first = self.publish(gate_versions={"15": [190, 1], "16": [195, 1]})
        fail = self.publish(stories=[], conclusion="failure", gate_versions={"15": [190, 2], "16": [195, 1]})
        self.assertEqual(first["comment_id"], fail["comment_id"])
        self.assertIn("Earlier verified run on this head", self.api.comments[0]["body"])
        self.assertNotIn("![", self.api.comments[0]["body"])
        older = self.publish(gate_versions={"15": [190, 1], "16": [195, 2]})
        self.assertEqual(older["status"], "superseded")
        self.assertNotIn("![", self.api.comments[0]["body"])
        recovered = self.publish(gate_versions={"15": [190, 3], "16": [195, 1]})
        self.assertEqual(recovered["comment_id"], first["comment_id"])
        self.assertIn("![Story recording]", self.api.comments[0]["body"])
        old_fail = self.publish(stories=[], conclusion="failure", gate_versions={"15": [190, 2], "16": [195, 1]})
        self.assertEqual(old_fail["status"], "superseded")
        self.assertEqual(len(self.api.comments), 1)

    def test_empty_first_run_publishes_status_and_can_become_verified(self):
        first = self.publish(stories=[])
        self.assertIn("No verified recording for this head", self.api.comments[0]["body"])
        self.assertNotIn("Previous head", self.api.comments[0]["body"])
        tree = self.api.objects[self.api.objects[first["media_commit"]]["tree"]]["tree"]
        self.assertEqual([entry["path"] for entry in tree], ["runs/100-1/status.json"])
        data = self.api.objects[tree[0]["sha"]]
        status = json.loads(data["content"])
        self.assertEqual(data["encoding"], "utf-8")
        self.assertEqual(status["pr_head_sha"], self.api.head)
        self.assertEqual(status["stories"], [])
        self.assertEqual(self.publish(stories=[])["status"], "unchanged")
        verified = self.publish(attempt=2)
        self.assertEqual(verified["comment_id"], first["comment_id"])
        self.assertIn("![Story recording]", self.api.comments[0]["body"])

    def test_incomplete_or_contradictory_result_performs_no_mutation(self):
        for conclusion, stories in (("pending", []), ("failure", [self.story])):
            with self.subTest(conclusion=conclusion), self.assertRaises(ValueError):
                self.publish(conclusion=conclusion, stories=stories)
        self.assertFalse(self.api.objects)
        self.assertFalse(self.api.comments)

    def test_real_git_tree_and_immutable_comment_links(self):
        receipt = self.publish()
        self.assertEqual(receipt["comment_id"], 1)
        tree_sha = self.api.objects[receipt["media_commit"]]["tree"]
        tree = self.api.objects[tree_sha]["tree"]
        for row in tree:
            name = row["path"].split("/")[-1]
            self.assertEqual(row["path"], "runs/100-1/" + name)
            blob = self.api.objects[row["sha"]]
            self.assertEqual(base64.b64decode(blob["content"]), (self.root / name).read_bytes())
            self.assertIn(f"/blob/{receipt['media_commit']}/{row['path']}?raw=true", self.api.comments[0]["body"])
        self.assertIn("![Story recording]", self.api.comments[0]["body"])
        self.assertIn("/attempts/1", self.api.comments[0]["body"])
        self.assertIn("0.7000", self.api.comments[0]["body"])

    def test_rerun_and_out_of_order_delivery(self):
        first = self.publish()
        second = self.publish(attempt=2)
        self.assertEqual(first["comment_id"], second["comment_id"])
        self.assertNotEqual(first["media_commit"], second["media_commit"])
        self.assertEqual(self.publish(attempt=2)["status"], "unchanged")
        self.assertEqual(self.publish()["status"], "superseded")
        self.assertEqual(self.publish("99", 15, "2025-01-22T12:00:00Z")["status"], "superseded")
        self.assertIn("/100/attempts/2", self.api.comments[0]["body"])
        self.assertEqual(len(self.api.comments), 1)

    def test_other_actors_cannot_claim_comment(self):
        foreign = {"id": 1, "user": {"id": 23, "type": "User"},
                   "performed_via_github_app": {"id": 42}, "body": comment_renderer.MARKER}
        self.api.comments.append(foreign.copy())
        self.assertEqual(self.publish()["comment_id"], 2)
        self.assertEqual(self.api.comments[0], foreign)
        self.api.comments[1].pop("performed_via_github_app")
        self.assertEqual(self.publish()["status"], "unchanged")
        self.api.comments[1]["user"]["id"] = 22
        with self.assertRaisesRegex(ValueError, "receipt disagrees"):
            self.publish(attempt=2)

    def test_changed_body_cannot_satisfy_existing_receipt(self):
        self.publish()
        self.api.comments[0]["body"] = self.api.comments[0]["body"].split("![Story recording]")[0]
        with self.assertRaisesRegex(ValueError, "receipt disagrees"):
            self.publish()

    def test_ambiguous_post_is_recovered_by_exact_body(self):
        self.api.lose_post_reply = True
        with self.assertRaises(TimeoutError):
            self.publish()
        self.assertEqual(self.publish()["status"], "unchanged")
        self.assertEqual(len(self.api.comments), 1)

    def test_unacknowledged_invisible_post_blocks_retry(self):
        self.api.block_post = True
        with self.assertRaises(TimeoutError):
            self.publish()
        self.api.block_post = False
        with self.assertRaises(app_writer.PublicationBusy):
            self.publish()
        self.assertEqual(self.api.comments, [])

    def test_abandoned_reservation_recovers_only_after_its_token_has_expired(self):
        self.api.block_post = True
        with self.assertRaises(TimeoutError):
            self.publish()
        self.api.block_post = False
        pub = app_writer._Publication(self.api, "example/engine", 12, 42)
        stuck, state = pub.tip()
        self.api.server_time += app_writer.WRITE_WINDOW
        with self.assertRaisesRegex(app_writer.PublicationBusy, "posting window"):
            pub.write_comment(stuck, state, None)
        self.api.server_time += app_writer.TAKEOVER_DELAY - app_writer.WRITE_WINDOW
        with self.assertRaisesRegex(app_writer.PublicationBusy, "might still"):
            self.publish(attempt=2)
        self.api.server_time += 1
        recovered = self.publish(attempt=2)
        self.assertEqual(recovered["status"], "published")
        with self.assertRaisesRegex(app_writer.PublicationBusy, "no longer owns"):
            pub.write_comment(stuck, state, None)
        self.assertEqual(len(self.api.comments), 1)
        self.assertIn("/attempts/2", self.api.comments[0]["body"])

    def test_deleted_comment_restored_exactly_with_a_new_id(self):
        self.publish()
        original = self.publish(attempt=2)
        body = self.api.comments.pop()["body"]
        restored = self.publish(attempt=1)
        self.assertEqual(restored["status"], "recreated")
        self.assertNotEqual(original["comment_id"], restored["comment_id"])
        self.assertEqual(restored["replaces_comment_id"], original["comment_id"])
        self.assertEqual(original["media_commit"], restored["media_commit"])
        self.assertEqual(self.api.comments[0]["body"], body)
        self.assertEqual(self.publish(attempt=3)["comment_id"], restored["comment_id"])
        self.assertEqual(len(self.api.comments), 1)

    def test_two_recoveries_of_one_expired_reservation_do_not_duplicate_comment(self):
        self.api.block_post = True
        with self.assertRaises(TimeoutError):
            self.publish()
        self.api.server_time += app_writer.TAKEOVER_DELAY + 1
        self.api.block_post = False
        pub = app_writer._Publication(self.api, "example/engine", 12, 42)
        stuck, state = pub.tip()
        with self.assertRaises(app_writer.PublicationBusy):
            # First recovery reopens the ref; the second has a stale tip.
            pub.reconcile(stuck, state, None)
            pub.reconcile(stuck, state, None)
        self.assertEqual(self.publish()["status"], "published")
        self.assertEqual(self.publish()["status"], "unchanged")
        self.assertEqual(len(self.api.comments), 1)

    def test_new_attempt_replaces_a_confirmed_deleted_comment(self):
        old = self.publish()
        self.api.comments.clear()
        replacement = self.publish(attempt=2)
        self.assertNotEqual(old["comment_id"], replacement["comment_id"])
        self.assertIn("/attempts/2", self.api.comments[0]["body"])
        self.assertEqual(len(self.api.comments), 1)

    def test_removed_marker_is_not_treated_as_deletion(self):
        self.publish()
        self.api.comments[0]["body"] = "Changed marker."
        with self.assertRaisesRegex(ValueError, "existing App comment"):
            self.publish(attempt=2)
        self.assertEqual(len(self.api.comments), 1)

    def test_pending_patch_releases_back_to_previous_confirmed_receipt(self):
        result = self.publish()
        from unittest.mock import patch
        with patch.object(app_writer._Publication, "write_comment", side_effect=TimeoutError):
            with self.assertRaises(TimeoutError):
                self.publish(attempt=2)
        self.api.server_time += app_writer.TAKEOVER_DELAY + 1
        newest = self.publish(attempt=3)
        self.assertEqual(newest["comment_id"], result["comment_id"])
        self.assertIn("/attempts/3", self.api.comments[0]["body"])

    def test_head_change_relinquishes_unwritten_reservation(self):
        self.api.fail_recheck = True
        with self.assertRaisesRegex(ValueError, "head changed"):
            self.publish()
        self.assertEqual(self.api.comments, [])
        self.assertEqual(self.publish("101")["status"], "published")

    def test_merge_change_relinquishes_unwritten_reservation(self):
        self.api.fail_merge_recheck = True
        err = None
        try:
            self.publish()
        except ValueError as exc:
            err = exc
        assert err is not None
        assert "test merge changed" in str(err)
        assert self.api.comments == []
        assert self.publish("101")["status"] == "published"

    def test_freshness_failure_relinquishes_unwritten_reservation(self):
        fail_on_call = 2
        for err in (
            ValueError("a newer recording workflow run or attempt exists"),
            TimeoutError("transient github error"),
            HTTPError("/actions/runs/100", 502, "bad gateway", {}, None),
        ):
            with self.subTest(exc=type(err).__name__):
                self.api = GitHub()
                calls = 0

                def check(err=err):
                    nonlocal calls
                    calls += 1
                    if calls == fail_on_call:
                        raise err

                caught = False
                try:
                    self.publish(freshness_check=check)
                except type(err):
                    caught = True
                assert caught
                assert calls == fail_on_call
                assert self.api.comments == []
                assert self.publish("101")["status"] == "published"

    def test_recreate_relinquishes_on_stale_merge_or_freshness_failure(self):
        fail_on_call = 2
        self.publish()
        self.api.comments.pop()
        self.api.pr_checks = 0
        self.api.fail_merge_recheck = True
        merge_err = None
        try:
            self.publish(tested_sha="b" * 40)
        except ValueError as exc:
            merge_err = exc
        assert merge_err is not None
        assert "test merge changed" in str(merge_err)
        assert self.api.comments == []
        self.api.fail_merge_recheck = False
        for err in (
            ValueError(
                "required workflow run or attempt changed before publication"
            ),
            HTTPError("/actions/runs/5", 502, "bad gateway", {}, None),
        ):
            with self.subTest(exc=type(err).__name__):
                calls = 0

                def check(err=err):
                    nonlocal calls
                    calls += 1
                    if calls == fail_on_call:
                        raise err

                caught = False
                try:
                    self.publish(freshness_check=check)
                except type(err):
                    caught = True
                assert caught
                assert self.api.comments == []
        assert self.publish("101")["status"] == "published"

    def test_two_processes_can_only_create_one_comment(self):
        from concurrent.futures import ThreadPoolExecutor
        self.api.creation_barrier = threading.Barrier(2)
        def race():
            try:
                return self.publish()["status"]
            except app_writer.PublicationBusy:
                return "busy"
        with ThreadPoolExecutor(max_workers=2) as pool:
            outcomes = list(pool.map(lambda _: race(), range(2)))
        self.assertCountEqual(outcomes, ["busy", "published"])
        self.assertEqual(len(self.api.comments), 1)


if __name__ == "__main__":
    unittest.main()
