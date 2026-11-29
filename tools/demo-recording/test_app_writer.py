"""Stateful GitHub Git/ref and comment contract tests for the App publisher."""

import base64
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
        self.tip = None
        self.objects = {}
        self.comments = []
        self.lock = threading.Lock()
        self.creation_barrier = None
        self.lose_post_reply = False
        self.block_post = False
        self.fail_recheck = False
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

    def _request(self, method, path, payload):
        if (method, path) == ("GET", "/pulls/12"):
            self.pr_checks += 1
            if self.fail_recheck and self.pr_checks == 2:
                self.head = "c" * 40
            return {"head": {"sha": self.head}, "state": "open"}
        if path.startswith("/git/ref/"):
            assert path == "/git/ref/heads/demo-evidence/pr-12"
            if self.tip is None:
                raise HTTPError(path, 404, "unknown ref", {}, None)
            return {"object": {"sha": self.tip}}
        if method == "POST" and path in ("/git/commits", "/git/blobs", "/git/trees"):
            sha = oid(payload)
            self.objects[sha] = payload
            return {"sha": sha}
        if path.startswith("/git/commits/") and method == "GET":
            return self.objects[path.rsplit("/", 1)[1]]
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
            comment = {"id": len(self.comments) + 1, "performed_via_github_app": {"id": 42},
                       "user": {"type": "Bot", "id": self.bot_user_id}, **payload}
            self.comments.append(comment)
            if self.lose_post_reply:
                self.lose_post_reply = False
                raise TimeoutError("response lost after commit")
            return comment
        if path.startswith("/issues/comments/") and method == "PATCH":
            comment = self.comments[int(path.rsplit("/", 1)[1]) - 1]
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

    def publish(self, run="100", attempt=1, start="2025-01-23T00:00:00Z"):
        e = dict(schema_version="v1", repo="example/engine", pr_number=12, pr_head_sha=self.api.head,
                 tested_sha="b" * 40, run_id=run, run_attempt=attempt, stories=[self.story])
        return app_writer.publish(self.api, "example/engine", 12, e, self.root, app_id=42,
                                  run_created_at=start, current_head=self.api.head, conclusion="success")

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

    def test_head_change_relinquishes_unwritten_reservation(self):
        self.api.fail_recheck = True
        with self.assertRaisesRegex(ValueError, "head changed"):
            self.publish()
        self.assertEqual(self.api.comments, [])
        self.assertEqual(self.publish("101")["status"], "published")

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
