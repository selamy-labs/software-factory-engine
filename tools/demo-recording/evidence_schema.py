"""Strict validation of untrusted StoryEvidence ProtoJSON and media."""

import datetime
import hashlib
import json
import math
import os
from pathlib import Path
import re
import stat

MIN_FRAMES = 20
MIN_BRIGHT_RATIO = 0.005
MAX_MEDIA_BYTES = 50 * 1024 * 1024
MAX_TOTAL_BYTES = 200 * 1024 * 1024
_ROOT = {"schema_version", "repo", "pr_number", "pr_head_sha", "tested_sha", "run_id", "run_attempt", "run_started_at", "ci_passed", "stories"}
_STORY = {"id", "title", "issue_or_spec", "status", "webm", "gif", "webm_sha256", "gif_sha256", "bright_ratio", "frames", "transport_receipt"}
_SHA = re.compile(r"[0-9a-f]{40}\Z")
_DIGEST = re.compile(r"[0-9a-f]{64}\Z")
_FILENAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}\.(?:webm|gif)\Z")


def _pairs(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate JSON field: " + key)
        result[key] = value
    return result


def _text(value, limit=512):
    return isinstance(value, str) and 0 < len(value) <= limit and not any(ord(c) < 32 for c in value)


def _integer(value, minimum=1):
    return type(value) is int and minimum <= value <= 2147483647


def _media(root, name, digest, extension):
    if not isinstance(name, str) or not _FILENAME.fullmatch(name) or not name.endswith(extension):
        raise ValueError("unsafe media filename")
    if not isinstance(digest, str) or not _DIGEST.fullmatch(digest):
        raise ValueError("invalid media digest")
    # Open relative to an already-open directory, refusing symlinks even if a
    # hostile process swaps the file between validation and open.
    directory = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
        try:
            info = os.fstat(fd)
            if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= MAX_MEDIA_BYTES:
                raise ValueError("invalid media size or type")
            with os.fdopen(fd, "rb", closefd=False) as stream:
                data = stream.read(MAX_MEDIA_BYTES + 1)
        finally:
            os.close(fd)
    finally:
        os.close(directory)
    if len(data) != info.st_size or len(data) > MAX_MEDIA_BYTES:
        raise ValueError("media changed or exceeds size cap")
    magic = (b"GIF87a", b"GIF89a") if extension == ".gif" else (b"\x1a\x45\xdf\xa3",)
    if not data.startswith(magic) or hashlib.sha256(data).hexdigest() != digest:
        raise ValueError("media magic or digest mismatch")
    return len(data)


def validate(evidence, directory):
    """Validate exact fields and bytes; return evidence, never a trust verdict."""
    if not isinstance(evidence, dict) or not (_ROOT - {"run_started_at", "ci_passed"}) <= set(evidence) <= _ROOT:
        raise ValueError("invalid evidence fields")
    if evidence["schema_version"] != "v1" or not isinstance(evidence["repo"], str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}", evidence["repo"]):
        raise ValueError("invalid version or repository")
    if not all(_integer(evidence[k]) for k in ("pr_number", "run_attempt")):
        raise ValueError("invalid PR or attempt")
    run_id = evidence["run_id"]
    if not isinstance(run_id, str) or not re.fullmatch(r"[1-9][0-9]{0,18}", run_id) or int(run_id) > 9223372036854775807:
        raise ValueError("invalid ProtoJSON run ID")
    if not all(isinstance(evidence[k], str) and _SHA.fullmatch(evidence[k]) for k in ("pr_head_sha", "tested_sha")):
        raise ValueError("invalid commit SHA")
    if "run_started_at" in evidence:
        try:
            started = datetime.datetime.fromisoformat(evidence["run_started_at"].replace("Z", "+00:00"))
            if started.utcoffset() != datetime.timedelta(0):
                raise ValueError("timestamp must be UTC")
        except (ValueError, TypeError, AttributeError) as exc:
            raise ValueError("invalid run timestamp") from exc
    if ("ci_passed" in evidence and type(evidence["ci_passed"]) is not bool) or not isinstance(evidence["stories"], list) or len(evidence["stories"]) > 100:
        raise ValueError("invalid CI result or stories")
    seen, names, total = set(), set(), 0
    for story in evidence["stories"]:
        if not isinstance(story, dict) or set(story) != _STORY:
            raise ValueError("invalid story fields")
        if not all(_text(story[k]) for k in ("id", "title", "issue_or_spec")) or story["id"] in seen:
            raise ValueError("invalid or duplicate story")
        seen.add(story["id"])
        if story["status"] not in ("verified", "failed", "missing") or not isinstance(story["transport_receipt"], str) or len(story["transport_receipt"]) > 4096:
            raise ValueError("invalid story status or receipt")
        ratio = story["bright_ratio"]
        if type(ratio) not in (int, float) or not math.isfinite(ratio) or not 0 <= ratio <= 1 or not _integer(story["frames"], 0):
            raise ValueError("invalid measurement")
        if story["status"] != "verified":
            if any(story[k] for k in ("webm", "gif", "webm_sha256", "gif_sha256")):
                raise ValueError("unverified story has media")
            continue
        if story["frames"] < MIN_FRAMES or ratio < MIN_BRIGHT_RATIO:
            raise ValueError("recording is below the verified media floor")
        for kind in ("webm", "gif"):
            name = story[kind]
            if name in names:
                raise ValueError("duplicate media filename")
            names.add(name)
            total += _media(Path(directory), name, story[kind + "_sha256"], "." + kind)
            if total > MAX_TOTAL_BYTES:
                raise ValueError("media exceeds total size cap")
    return evidence


def load(path, directory):
    """Load JSON without accepting duplicate fields or non-finite numbers."""
    with open(path, "rb") as stream:
        data = stream.read(1024 * 1024 + 1)
    if len(data) > 1024 * 1024:
        raise ValueError("evidence exceeds size cap")
    evidence = json.loads(data, object_pairs_hook=_pairs, parse_constant=lambda _: (_ for _ in ()).throw(ValueError("invalid JSON number")))
    return validate(evidence, directory)
