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


def metadata(body):
    """Read the single renderer metadata marker or fail closed."""
    matches = re.findall(r"<!-- story-evidence-meta:(.*?) -->", body)
    if body.count(MARKER) != 1 or len(matches) != 1:
        raise ValueError("missing or ambiguous evidence marker")
    data = json.loads(matches[0])
    if set(data) != {"pr_head_sha", "run_started_at", "run_id", "run_attempt"} or not _SHA.fullmatch(data["pr_head_sha"]):
        raise ValueError("invalid prior metadata")
    _order(data)
    return data


def render(evidence, object_sha, current_head, previous_body="", *, run_started_at, conclusion):
    """Render after validation and native checks, while holding a durable fence.

    object_sha is the trusted publisher's immutable media commit, never an
    artifact-provided URL. This function alone does not serialize writers.
    """
    if not _SHA.fullmatch(object_sha) or evidence["pr_head_sha"] != current_head:
        raise ValueError("invalid object or stale PR head")
    meta = {key: evidence[key] for key in ("pr_head_sha", "run_id", "run_attempt")}
    meta["run_started_at"] = run_started_at
    _order(meta)
    if conclusion != "success":
        raise ValueError("native CI run did not succeed")
    if previous_body:
        prior = metadata(previous_body)
        if _order(meta) <= _order(prior):
            raise ValueError("older or duplicate evidence")
    repo = evidence["repo"]
    base = f"https://github.com/{repo}/blob/{object_sha}/runs/{evidence['run_id']}-{evidence['run_attempt']}"
    run = f"https://github.com/{repo}/actions/runs/{evidence['run_id']}/attempts/{evidence['run_attempt']}"
    lines = [MARKER, META_PREFIX + json.dumps(meta, sort_keys=True, separators=(",", ":")) + " -->", "### Story evidence", "", f"- **PR head SHA:** `{current_head}`", f"- **Tested {'merge ' if evidence['tested_sha'] != current_head else ''}SHA:** `{evidence['tested_sha']}`", f"- **CI run:** [View run]({run})", f"- **CI result:** {conclusion}", ""]
    for story in evidence["stories"]:
        lines.extend([f"#### {_escape(story['title'])} ({_escape(story['id'])})", f"{_escape(story['issue_or_spec'])} — **{story['status']}**"])
        if story["status"] == "verified":
            gif = base + "/" + quote(story["gif"], safe="") + "?raw=true"
            webm = base + "/" + quote(story["webm"], safe="") + "?raw=true"
            lines.extend([f"![Story recording]({gif})", f"[Download WebM]({webm}) · Bright Ratio: {story['bright_ratio']:.4f} · {story['frames']} frames"])
        lines.append("")
    return "\n".join(lines)
