"""Publish validated recordings using the trusted Factory App installation.

The operator reserves demo-evidence/pr-* for this App. A non-forced ref advance
reserves the comment for one invocation. The reservation itself retains the
media. No source checkout is consulted and the PR branch is never modified.
"""

import base64
import hashlib
import json
import os
import re
import stat
import uuid

import comment_renderer as renderer
import evidence_schema


class PublicationBusy(RuntimeError):
    """A previous writer still owns the ref or its comment write is unresolved."""


def _sha(value):
    if not isinstance(value, str) or not re.fullmatch("[a-f0-9]{40}", value):
        raise ValueError("invalid Git object ID")
    return value


def _media_bytes(directory, filename, digest):
    # Hash the exact bytes used in the Git request, including if the producer
    # directory changed since the original artifact validation.
    directory_fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fd = os.open(filename, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory_fd)
        with os.fdopen(fd, "rb") as stream:
            info = os.fstat(stream.fileno())
            if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= evidence_schema.MAX_MEDIA_BYTES:
                raise ValueError("invalid media file")
            data = stream.read(info.st_size + 1)
    finally:
        os.close(directory_fd)
    if len(data) != info.st_size or hashlib.sha256(data).hexdigest() != digest:
        raise ValueError("media changed after validation")
    return data


class _Publication:
    def __init__(self, api, repo, pr, app_id):
        self.api = api
        self.base = f"/repos/{repo}"
        self.branch = f"heads/demo-evidence/pr-{pr}"
        self.pr = pr
        self.app_id = app_id

    def request(self, method, path, data=None):
        return self.api.request(method, self.base + path, data)

    def tip(self):
        try:
            ref = self.request("GET", "/git/ref/" + self.branch)
        except Exception as exc:
            if getattr(exc, "code", None) == 404:
                return None, None
            raise
        sha = _sha(ref["object"]["sha"])
        commit = self.request("GET", "/git/commits/" + sha)
        prefix = "Factory recording publication\n\n"
        if not commit["message"].startswith(prefix):
            raise ValueError("reserved recording ref contains an unknown commit")
        state = json.loads(commit["message"][len(prefix):])
        if state.get("phase") not in {"idle", "posting"}:
            raise ValueError("unknown publication phase")
        return sha, state

    def advance(self, parent, tree, state, *, media_parent=None):
        commit = self.request("POST", "/git/commits", {
            "message": "Factory recording publication\n\n" + json.dumps(state, sort_keys=True),
            "tree": tree, "parents": [media_parent or parent] if media_parent or parent else [],
        })
        new = _sha(commit["sha"])
        try:
            if parent:
                ref = self.request("PATCH", "/git/refs/" + self.branch, {"sha": new, "force": False})
            else:
                ref = self.request("POST", "/git/refs", {"sha": new, "ref": "refs/" + self.branch})
        except Exception as exc:
            if getattr(exc, "code", None) in (409, 422):
                raise PublicationBusy("recording ref changed; reread before retry") from exc
            raise
        if ref["object"]["sha"] != new:
            raise ValueError("GitHub returned a different publication tip")
        return new

    def media_tree(self, evidence, directory):
        entries = []
        prefix = f"runs/{evidence['run_id']}-{evidence['run_attempt']}/"
        for story in evidence["stories"]:
            if story["status"] != "verified":
                continue
            for kind in ("webm", "gif"):
                name = story[kind]
                data = _media_bytes(directory, name, story[kind + "_sha256"])
                blob = self.request("POST", "/git/blobs", {
                    "content": base64.b64encode(data).decode("ascii"), "encoding": "base64",
                })
                entries.append({"path": prefix + name, "mode": "100644", "type": "blob", "sha": _sha(blob["sha"])})
        if not entries:
            raise ValueError("no verified recording to publish")
        return _sha(self.request("POST", "/git/trees", {"tree": entries})["sha"])

    def owned(self, comment):
        user = comment.get("user") or {}
        if user.get("type") != "Bot":
            return False
        bot_id = getattr(self.api, "bot_user_id", None)
        if bot_id is not None and user.get("id") != bot_id:
            return False
        app = comment.get("performed_via_github_app")
        if app:
            return app.get("id") == self.app_id
        return type(bot_id) is int and user.get("id") == bot_id

    def comment(self):
        comments = self.api.pages(self.base + f"/issues/{self.pr}/comments?per_page=100")
        matches = [c for c in comments if self.owned(c) and renderer.MARKER in c["body"]]
        if len(matches) > 1:
            raise ValueError("multiple Factory App recording comments")
        return matches[0] if matches else None

    def check_head(self, expected):
        pr = self.request("GET", f"/pulls/{self.pr}")
        if pr["state"] != "open" or pr["head"]["sha"] != expected:
            raise ValueError("PR closed or head changed before publication")

    def finish(self, reservation, state, comment):
        if not self.owned(comment) or not isinstance(comment.get("id"), int):
            raise ValueError("comment ownership could not be verified")
        receipt = dict(phase="idle", media_commit=state["media_commit"], meta=state["meta"],
                       body_digest=state["body_digest"], comment_id=comment["id"])
        self.advance(reservation, state["tree"], receipt)
        return receipt

    def reconcile(self, tip, state, comment):
        if not comment or (state["comment_id"] is not None and comment["id"] != state["comment_id"]):
            raise PublicationBusy("reservation pending; matching App comment has not appeared")
        # The full body digest binds the immutable media commit and every field,
        # not merely a marker that might already exist from an older attempt.
        if _body_digest(comment["body"]) != state["body_digest"]:
            raise PublicationBusy("prior comment write is unresolved")
        return self.finish(tip, state, comment)


def _body_digest(body):
    return hashlib.sha256(body.encode("utf-8")).hexdigest()


def _result(status, publication, receipt):
    cid = receipt["comment_id"]
    return {"status": status, "comment_id": cid, "media_commit": receipt["media_commit"],
            "comment_url": f"https://github.com/{publication.base.removeprefix('/repos/')}/pull/{publication.pr}#issuecomment-{cid}"}


def publish(api, repo, pr_number, validated_evidence, directory, *, app_id, run_created_at, current_head, conclusion):
    """Publish once using verified native inputs. The injected API must not retry writes."""
    evidence = evidence_schema.validate(validated_evidence, directory)
    if (repo, pr_number, current_head, conclusion) != (evidence["repo"], evidence["pr_number"], evidence["pr_head_sha"], "success"):
        raise ValueError("publication identity or conclusion mismatch")
    if type(app_id) is not int or app_id <= 0:
        raise ValueError("invalid trusted App ID")
    pub = _Publication(api, repo, pr_number, app_id)
    pub.check_head(current_head)
    tip, prior = pub.tip()
    comment = pub.comment()
    desired = dict(pr_head_sha=current_head, run_started_at=run_created_at, run_id=evidence["run_id"], run_attempt=evidence["run_attempt"])
    order = renderer._order(desired)
    if prior and prior["phase"] == "posting":
        pub.reconcile(tip, prior, comment)
        tip, prior = pub.tip()
        # Another writer may have acquired the ref immediately after recovery.
        if not prior or prior["phase"] != "idle":
            raise PublicationBusy("another publisher acquired the recovered ref")
        comment = pub.comment()
    if prior and prior.get("comment_id") is not None:
        if (not comment or comment["id"] != prior["comment_id"]
                or _body_digest(comment["body"]) != prior["body_digest"]):
            raise ValueError("publication receipt disagrees with App comment")
        if order <= renderer._order(prior["meta"]):
            status = "unchanged" if desired == prior["meta"] else "superseded"
            return _result(status, pub, prior)
    elif comment:
        # An absent or deleted fence must never silently reset ordering.
        raise ValueError("App comment exists but its publication receipt is missing")

    tree = pub.media_tree(evidence, directory)
    # Keep the media commit reachable as the reservation's parent. Its SHA
    # can then be rendered and bound to the reservation before the first write.
    media = _sha(pub.request("POST", "/git/commits", {
        "tree": tree, "parents": [tip] if tip else [], "message": "Record verified story media",
    })["sha"])
    body = renderer.render(evidence, media, current_head, comment["body"] if comment else "",
                           run_started_at=run_created_at, conclusion=conclusion)
    if len(body.encode("utf-8")) > 65536:
        raise ValueError("recording comment exceeds GitHub size limit")
    state = dict(phase="posting", meta=desired, tree=tree, media_commit=media, nonce=uuid.uuid4().hex,
                 body_digest=_body_digest(body), comment_id=comment["id"] if comment else None)
    reserved = pub.advance(tip, tree, state, media_parent=media)
    try:
        pub.check_head(current_head)
    except ValueError:
        # No comment mutation was issued. Relinquish this reservation, keeping
        # the last confirmed receipt as the freshness watermark.
        pub.advance(reserved, tree, prior or {"phase": "idle", "comment_id": None})
        raise
    if comment:
        result = pub.request("PATCH", f"/issues/comments/{comment['id']}", {"body": body})
    else:
        result = pub.request("POST", f"/issues/{pr_number}/comments", {"body": body})
    if result.get("body") != body or (comment and result["id"] != comment["id"]):
        raise ValueError("GitHub comment response did not match publication")
    receipt = pub.finish(reserved, state, result)
    return _result("published", pub, receipt)
