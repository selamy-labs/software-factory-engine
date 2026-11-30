"""Package the Engine recorder's verified media for the trusted Factory publisher."""

import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

from evidence_schema import MIN_BRIGHT_RATIO, MIN_FRAMES


def copy_media(directory, output, record, source_key, kind, story_id):
    source_name = record[source_key + "_file"]
    if Path(source_name).name != source_name or not source_name.endswith("." + kind):
        raise ValueError("unexpected recording filename")
    source = directory / source_name
    digest = record[source_key + "_sha256"]
    if source.is_symlink() or not source.is_file():
        raise ValueError("missing regular media file")
    with source.open("rb") as stream:
        if hashlib.file_digest(stream, "sha256").hexdigest() != digest:
            raise ValueError("recorded media digest mismatch")
    filename = story_id + "." + kind
    shutil.copyfile(source, output / filename)
    return filename, digest


def pack(source, output, envelope):
    output.mkdir(parents=True, exist_ok=False)
    stories = []
    # The root manifest covers the board and CLI. The hosted recorder also
    # checks an owner receipt for each story and lists any outstanding gaps.
    for path in (source / "manifest.json", source / "hosted" / "hosted-manifest.json"):
        manifest = json.loads(path.read_text())
        if manifest["commit"] != envelope["tested_sha"] or not manifest["recordings"]:
            raise ValueError("wrong or empty source recording manifest")
        for recording in manifest["recordings"]:
            story_id = recording["scenario"]
            if not re.fullmatch(r"[a-zA-Z0-9_-]+", story_id) or any(s["id"] == story_id for s in stories):
                raise ValueError("invalid or duplicate recording ID")
            row = dict(id=story_id, title=recording.get("checklist_row") or recording["visible_outcome"],
                       issue_or_spec=recording.get("acceptance_spec", "specs/002-single-worker-batch-pilot/spec.md"),
                       status="missing", webm="", gif="", webm_sha256="", gif_sha256="", frames=0,
                       bright_ratio=0.0, transport_receipt=recording.get("wire_receipt_summary", ""))
            if recording.get("status", "implemented") == "implemented":
                frames = recording["frames"]
                ratio = float(recording["bright_ratio"])
                if frames < MIN_FRAMES or not MIN_BRIGHT_RATIO <= ratio <= 1:
                    raise ValueError("recording failed the full-video measurement")
                row["webm"], row["webm_sha256"] = copy_media(path.parent, output, recording, "video", "webm", story_id)
                row["gif"], row["gif_sha256"] = copy_media(path.parent, output, recording, "gif", "gif", story_id)
                row.update(status="verified", frames=frames, bright_ratio=ratio)
            stories.append(row)
    (output / "evidence.json").write_text(json.dumps({**envelope, "stories": stories}, indent=2) + "\n")


if __name__ == "__main__":
    pr = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())["pull_request"]
    tested = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    pack(Path(sys.argv[1]), Path(sys.argv[2]), dict(
        schema_version="v1", repo=os.environ["GITHUB_REPOSITORY"], pr_number=pr["number"],
        pr_head_sha=pr["head"]["sha"], tested_sha=tested, run_id=os.environ["GITHUB_RUN_ID"],
        run_attempt=int(os.environ["GITHUB_RUN_ATTEMPT"])))
