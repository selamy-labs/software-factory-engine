"""Render validated story evidence using immutable GitHub object references."""

import datetime
import html
import json
import re
from urllib.parse import quote

MARKER = "<!-- story-evidence:v1 -->"
META_PREFIX = "<!-- story-evidence-meta:"
_SHA = re.compile(r"[0-9a-f]{40}\Z")


def _escape(value):
    # Avoid Markdown and HTML injection from untrusted story text.
    return html.escape(value, quote=True).replace("\\", "&#92;").replace("[", "&#91;").replace("]", "&#93;").replace("*", "&#42;").replace("_", "&#95;").replace("`", "&#96;")


def _order(meta):
    date = datetime.datetime.fromisoformat(meta["run_started_at"].replace("Z", "+00:00"))
    if date.utcoffset() != datetime.timedelta(0):
        raise ValueError("timestamp must be UTC")
    return (date, int(meta["run_id"]), int(meta["run_attempt"]))


TERMINAL = {"success", "failure", "cancelled", "timed_out", "action_required", "neutral", "skipped", "stale", "startup_failure"}


def gate_vector(value):
    if not isinstance(value, dict):
        raise ValueError("invalid gate versions")
    for key, pair in value.items():
        if not isinstance(key, str) or not re.fullmatch(r"[1-9][0-9]*", key):
            raise ValueError("invalid workflow ID in gate versions")
        if not isinstance(pair, list) or len(pair) != 2 or any(type(item) is not int or item <= 0 for item in pair):
            raise ValueError("invalid gate run or attempt")
    return value


def order_observation(desired, previous):
    """Only advance the same producer attempt if all mandatory gates agree or advance."""
    current, prior = _order(desired), _order(previous)
    if current != prior:
        return 1 if current > prior else -1
    left, right = gate_vector(desired.get("gate_versions", {})), gate_vector(previous.get("gate_versions", {}))
    if left.keys() != right.keys() or any(pair < right[key] for key, pair in left.items()):
        return -1
    return int(left != right)


def has_verified(evidence, conclusion):
    if conclusion not in TERMINAL:
        raise ValueError("recording requires a terminal native conclusion")
    recorded = any(story["status"] == "verified" for story in evidence["stories"])
    if recorded and conclusion != "success":
        raise ValueError("failed native gate cannot verify story media")
    return recorded


def previous_link(repo, previous, head):
    if not _SHA.fullmatch(previous["pr_head_sha"]) or not _SHA.fullmatch(previous["media_commit"]):
        raise ValueError("invalid previous recording identity")
    run, attempt = previous["run_id"], previous["run_attempt"]
    if not isinstance(run, str) or not re.fullmatch(r"[1-9][0-9]*", run) or type(attempt) is not int or attempt < 1:
        raise ValueError("invalid previous recording source")
    label = "Previous head" if previous["pr_head_sha"] != head else "Earlier verified run on this head"
    link = f"https://github.com/{repo}/tree/{previous['media_commit']}/runs/{run}-{attempt}"
    return f"{label} `{previous['pr_head_sha']}` · [View earlier verified recordings]({link})"


def metadata(body):
    """Read the single renderer metadata marker or fail closed."""
    matches = re.findall(r"<!-- story-evidence-meta:(.*?) -->", body)
    if body.count(MARKER) != 1 or len(matches) != 1:
        raise ValueError("missing or ambiguous evidence marker")
    data = json.loads(matches[0])
    if (set(data) - {"gate_versions"} != {"pr_head_sha", "run_started_at", "run_id", "run_attempt"}
            or not _SHA.fullmatch(data["pr_head_sha"])):
        raise ValueError("invalid prior metadata")
    _order(data)
    gate_vector(data.get("gate_versions", {}))
    return data


def render(evidence, object_sha, current_head, previous_body="", *, run_started_at, conclusion, last_verified=None, gate_versions=None):
    """Render after validation and native checks, while holding a durable fence.

    object_sha is the trusted publisher's immutable media commit, never an
    artifact-provided URL. This function alone does not serialize writers.
    """
    if not _SHA.fullmatch(object_sha) or evidence["pr_head_sha"] != current_head:
        raise ValueError("invalid object or stale PR head")
    meta = {key: evidence[key] for key in ("pr_head_sha", "run_id", "run_attempt")}
    meta["run_started_at"] = run_started_at
    _order(meta)
    recorded = has_verified(evidence, conclusion)
    if gate_versions:
        meta["gate_versions"] = gate_vector(gate_versions)
    if previous_body:
        prior = metadata(previous_body)
        if order_observation(meta, prior) <= 0:
            raise ValueError("older or duplicate evidence")
    repo = evidence["repo"]
    base = f"https://github.com/{repo}/blob/{object_sha}/runs/{evidence['run_id']}-{evidence['run_attempt']}"
    run = f"https://github.com/{repo}/actions/runs/{evidence['run_id']}/attempts/{evidence['run_attempt']}"
    lines = [MARKER, META_PREFIX + json.dumps(meta, sort_keys=True, separators=(",", ":")) + " -->",
             "### Story evidence", "", f"- **PR head SHA:** `{current_head}`"]
    if recorded:
        kind = "merge " if evidence["tested_sha"] != current_head else ""
        lines.append(f"- **Tested {kind}SHA:** `{evidence['tested_sha']}`")
    lines += [f"- **CI run:** [View run]({run})", f"- **CI result:** {conclusion}", ""]
    if not recorded:
        lines += ["**No verified recording for this head.**", ""]
        if last_verified:
            lines += [previous_link(repo, last_verified, current_head), ""]
    for story in evidence["stories"]:
        lines.extend([f"#### {_escape(story['title'])} ({_escape(story['id'])})", f"{_escape(story['issue_or_spec'])} — **{story['status']}**"])
        if story["status"] == "verified":
            gif = base + "/" + quote(story["gif"], safe="") + "?raw=true"
            webm = base + "/" + quote(story["webm"], safe="") + "?raw=true"
            lines.extend([f"![Story recording]({gif})", f"[Download WebM]({webm}) · Bright Ratio: {story['bright_ratio']:.4f} · {story['frames']} frames"])
        lines.append("")
    return "\n".join(lines)
