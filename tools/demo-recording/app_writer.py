"""Publish validated recordings using the trusted Factory App installation.

The operator reserves demo-evidence/pr-* for this App. A non-forced ref advance
reserves the comment for one invocation. The reservation itself retains the
media. No source checkout is consulted and the PR branch is never modified.
"""

import base64
import datetime
import hashlib
import json
import os
import re
import stat
import uuid

import comment_renderer as renderer
import evidence_schema


# Each invocation receives one nonrenewable GitHub installation token. Its
# one-hour lifetime starts before the reservation commit. The launcher kills
# the writer at ten minutes. Takeover waits an additional fifteen minutes
# beyond token expiry for the final bounded GitHub request and its readback.
WRITE_WINDOW = 10 * 60
TAKEOVER_DELAY = 75 * 60


def _github_time(api):
    now = getattr(api, "server_time", None)
    if type(now) not in (int, float) or now <= 0:
        raise PublicationBusy("GitHub server time unavailable")
    return now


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
        if state["phase"] == "posting":
            # GitHub assigns this date: advance never supplies author or
            # committer dates. This also dates reservations from earlier releases.
            stamped = datetime.datetime.fromisoformat(commit["committer"]["date"].replace("Z", "+00:00"))
            if stamped.utcoffset() != datetime.timedelta(0):
                raise ValueError("GitHub reservation timestamp must be UTC")
            state["committed_at"] = stamped.timestamp()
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

    def media_tree(self, evidence, directory, conclusion):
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
            # Use the existing StoryEvidence wire representation. A terminal
            # run without verified media only asserts the native PR identity.
            status = dict(evidence, ci_passed=(conclusion == "success"))
            status.pop("tested_sha", None)
            status.pop("run_started_at", None)
            blob = self.request("POST", "/git/blobs", {"encoding": "utf-8", "content": json.dumps(status, sort_keys=True)})
            entries.append({"path": prefix + "status.json", "mode": "100644", "type": "blob", "sha": _sha(blob["sha"])})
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

    def check_head(self, expected, *, expected_merge=None, freshness_check=None):
        pr = self.request("GET", f"/pulls/{self.pr}")
        if pr["state"] != "open" or pr["head"]["sha"] != expected:
            raise ValueError("PR closed or head changed before publication")
        if expected_merge is not None and pr.get("merge_commit_sha") != expected_merge:
            raise ValueError("PR test merge changed before publication")
        if freshness_check is not None:
            freshness_check()

    def assert_deleted(self, comment_id):
        # A marker missing from a list can also mean someone edited its body.
        # A direct native 404 is required before assigning a different ID.
        try:
            self.request("GET", f"/issues/comments/{comment_id}")
        except Exception as exc:
            if getattr(exc, "code", None) == 404:
                return
            raise
        raise ValueError("publication receipt disagrees with existing App comment")

    def finish(self, reservation, state, comment):
        if not self.owned(comment) or type(comment.get("id")) is not int:
            raise ValueError("comment ownership could not be verified")
        receipt = {k: state[k] for k in ("meta", "media_commit", "body_digest", "last_verified", "conclusion", "replaces_comment_id")
                   if k in state}
        receipt.update(phase="idle", body=comment["body"], comment_id=comment["id"])
        self.advance(reservation, state["tree"], receipt)
        return receipt

    def previous(self, state):
        if "previous_tip" in state:
            parent = state["previous_tip"]
        else:
            # v1 reservations were children of the media commit whose parent
            # was the prior idle receipt. These immutable links survive a crash.
            media = self.request("GET", "/git/commits/" + _sha(state["media_commit"]))
            parents = media["parents"]
            parent = parents[0]["sha"] if parents else None
        if parent is None:
            return {"phase": "idle", "comment_id": None}
        commit = self.request("GET", "/git/commits/" + _sha(parent))
        prefix = "Factory recording publication\n\n"
        if not commit["message"].startswith(prefix):
            raise ValueError("invalid previous publication receipt")
        previous = json.loads(commit["message"][len(prefix):])
        if previous.get("phase") != "idle":
            raise ValueError("previous publication receipt was not idle")
        return previous

    def reconcile(self, tip, state, comment):
        if (comment and state["comment_id"] in (None, comment["id"])
                and _body_digest(comment["body"]) == state["body_digest"]):
            return self.finish(tip, state, comment)
        if _github_time(self.api) - state["committed_at"] <= TAKEOVER_DELAY:
            raise PublicationBusy("prior writer might still be able to post")
        if self.tip()[0] != tip:
            raise PublicationBusy("recording reservation changed")
        # The old invocation is now quiescent, including its one-shot token.
        # Rescan before a non-forced CAS. A lost acknowledgement is finalized.
        comment = self.comment()
        if (comment and state["comment_id"] in (None, comment["id"])
                and _body_digest(comment["body"]) == state["body_digest"]):
            return self.finish(tip, state, comment)
        previous = self.previous(state)
        if comment and (comment["id"] != previous.get("comment_id")
                        or _body_digest(comment["body"]) != previous.get("body_digest")):
            raise ValueError("cannot reconcile modified App comment")
        if not comment and previous.get("comment_id"):
            self.assert_deleted(previous["comment_id"])
        self.advance(tip, state["tree"], previous)
        return previous

    def write_comment(self, reserved, state, comment):
        actual, active = self.tip()
        if actual != reserved or active["phase"] != "posting":
            raise PublicationBusy("writer no longer owns the recording ref")
        if not 0 <= _github_time(self.api) - active["committed_at"] < WRITE_WINDOW:
            raise PublicationBusy("recording writer exceeded its posting window")
        if comment:
            return self.request("PATCH", f"/issues/comments/{comment['id']}", {"body": state["body"]})
        return self.request("POST", f"/issues/{self.pr}/comments", {"body": state["body"]})

    def recreate(
        self, tip, prior, current_head, *, expected_merge=None, freshness_check=None
    ):
        # An older delivery can restore the exact latest receipt, never its own
        # superseded body. Retain the older immutable media commit and links.
        body = prior.get("body")
        if not body or _body_digest(body) != prior["body_digest"]:
            raise ValueError(
                "legacy receipt cannot restore its body; run a new producer attempt"
            )
        if prior["meta"]["pr_head_sha"] != current_head:
            raise ValueError(
                "deleted receipt belongs to another head; run CI for the current head"
            )
        commit = self.request("GET", "/git/commits/" + _sha(prior["media_commit"]))
        tree = _sha(commit["tree"]["sha"])
        state = dict(
            prior,
            phase="posting",
            previous_tip=tip,
            tree=tree,
            nonce=uuid.uuid4().hex,
            comment_id=None,
            replaces_comment_id=prior["comment_id"],
        )
        reserved = self.advance(tip, tree, state)
        try:
            self.check_head(
                current_head,
                expected_merge=expected_merge,
                freshness_check=freshness_check,
            )
            if self.comment():
                raise PublicationBusy("another App comment appeared before recreation")
            self.assert_deleted(prior["comment_id"])
        except Exception:
            self.advance(reserved, tree, prior)
            raise
        result = self.write_comment(reserved, state, None)
        if result.get("body") != body:
            raise ValueError("recreated comment does not match confirmed receipt")
        return self.finish(reserved, state, result)


def _body_digest(body):
    return hashlib.sha256(body.encode("utf-8")).hexdigest()


def _result(status, publication, receipt):
    cid = receipt["comment_id"]
    result = {"status": status, "comment_id": cid, "media_commit": receipt["media_commit"],
              "comment_url": f"https://github.com/{publication.base.removeprefix('/repos/')}/pull/{publication.pr}#issuecomment-{cid}"}
    if "replaces_comment_id" in receipt:
        result["replaces_comment_id"] = receipt["replaces_comment_id"]
    return result


def _resolve_last_verified(recorded, prior, current_head, media, evidence):
    if recorded:
        return dict(
            pr_head_sha=current_head,
            media_commit=media,
            run_id=evidence["run_id"],
            run_attempt=evidence["run_attempt"],
        )
    if not prior or not prior.get("comment_id"):
        return None
    # Legacy receipts could only be created for successful verified clips.
    if "last_verified" in prior:
        return prior["last_verified"]
    old = prior["meta"]
    return dict(
        pr_head_sha=old["pr_head_sha"],
        media_commit=prior["media_commit"],
        run_id=old["run_id"],
        run_attempt=old["run_attempt"],
    )


def _assert_pre_write_fresh(pub, head_check, comment, prior):
    current_head, expected_merge, freshness_check = head_check
    pub.check_head(
        current_head, expected_merge=expected_merge, freshness_check=freshness_check
    )
    if not comment and prior and prior.get("comment_id"):
        if pub.comment():
            raise PublicationBusy("another App comment appeared before replacement")
        pub.assert_deleted(prior["comment_id"])


def publish(
    api,
    repo,
    pr_number,
    validated_evidence,
    directory,
    *,
    app_id,
    run_created_at,
    current_head,
    conclusion,
    gate_versions=None,
    **options,
):
    """Publish once with verified inputs. The injected API must not retry writes."""
    freshness_check = options.pop("freshness_check", None)
    if options:
        raise TypeError(f"unexpected options: {sorted(options)}")
    evidence = evidence_schema.validate(validated_evidence, directory)
    if (repo, pr_number, current_head) != (
        evidence["repo"],
        evidence["pr_number"],
        evidence["pr_head_sha"],
    ):
        raise ValueError("publication identity mismatch")
    recorded = renderer.has_verified(evidence, conclusion)
    gates = renderer.gate_vector({} if gate_versions is None else gate_versions)
    if type(app_id) is not int or app_id <= 0:
        raise ValueError("invalid trusted App ID")
    expected_merge = (
        evidence["tested_sha"] if evidence["tested_sha"] != current_head else None
    )
    pub = _Publication(api, repo, pr_number, app_id)
    pub.check_head(
        current_head, expected_merge=expected_merge, freshness_check=freshness_check
    )
    tip, prior = pub.tip()
    comment = pub.comment()
    desired = dict(pr_head_sha=current_head, run_started_at=run_created_at, run_id=evidence["run_id"], run_attempt=evidence["run_attempt"])
    if gates:
        desired["gate_versions"] = gates
    renderer._order(desired)
    if prior and prior["phase"] == "posting":
        pub.reconcile(tip, prior, comment)
        tip, prior = pub.tip()
        # Another writer may have acquired the ref immediately after recovery.
        if not prior or prior["phase"] != "idle":
            raise PublicationBusy("another publisher acquired the recovered ref")
        comment = pub.comment()
    if prior and prior.get("comment_id") is not None:
        if comment:
            if comment["id"] != prior["comment_id"] or _body_digest(comment["body"]) != prior["body_digest"]:
                raise ValueError("publication receipt disagrees with App comment")
        else:
            pub.assert_deleted(prior["comment_id"])
        comparison = renderer.order_observation(desired, prior["meta"])
        # Legacy idle receipts contain the digest but not a replayable body.
        # The same authenticated observation can generate a new current body.
        rebuild_legacy = not comment and not prior.get("body") and desired == prior["meta"]
        if comparison <= 0 and not rebuild_legacy:
            if not comment:
                recreated = pub.recreate(
                    tip,
                    prior,
                    current_head,
                    expected_merge=expected_merge,
                    freshness_check=freshness_check,
                )
                return _result("recreated", pub, recreated)
            status = "unchanged" if desired == prior["meta"] else "superseded"
            return _result(status, pub, prior)
    elif comment:
        # An absent or deleted fence must never silently reset ordering.
        raise ValueError("App comment exists but its publication receipt is missing")

    tree = pub.media_tree(evidence, directory, conclusion)
    # Keep the media commit reachable as the reservation's parent. Its SHA
    # can then be rendered and bound to the reservation before the first write.
    media = _sha(pub.request("POST", "/git/commits", {
        "tree": tree, "parents": [tip] if tip else [], "message": "Record verified story media" if recorded else "Record current CI evidence status",
    })["sha"])
    last_verified = _resolve_last_verified(
        recorded, prior, current_head, media, evidence
    )
    body = renderer.render(evidence, media, current_head, comment["body"] if comment else "",
                           run_started_at=run_created_at, conclusion=conclusion, last_verified=last_verified, gate_versions=gates)
    if len(body.encode("utf-8")) > 65536:
        raise ValueError("recording comment exceeds GitHub size limit")
    state = dict(phase="posting", meta=desired, tree=tree, media_commit=media, nonce=uuid.uuid4().hex,
                 body_digest=_body_digest(body), comment_id=comment["id"] if comment else None)
    state.update(body=body, previous_tip=tip)
    if not comment and prior and prior.get("comment_id"):
        state["replaces_comment_id"] = prior["comment_id"]
    state.update(last_verified=last_verified, conclusion=conclusion)
    reserved = pub.advance(tip, tree, state, media_parent=media)
    try:
        _assert_pre_write_fresh(
            pub, (current_head, expected_merge, freshness_check), comment, prior
        )
    except Exception:
        # No comment mutation was issued. Relinquish this reservation, keeping
        # the last confirmed receipt as the freshness watermark.
        pub.advance(reserved, tree, prior or {"phase": "idle", "comment_id": None})
        raise
    result = pub.write_comment(reserved, state, comment)
    if result.get("body") != body or (comment and result["id"] != comment["id"]):
        raise ValueError("GitHub comment response did not match publication")
    receipt = pub.finish(reserved, state, result)
    return _result("published", pub, receipt)
