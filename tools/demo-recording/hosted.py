"""Export, verify, measure Bright Ratio, and validate wire receipts for hosted #48/#50 stories."""
import argparse
import base64
import hashlib
import importlib.util
import json
from pathlib import Path, PurePosixPath
import subprocess
import sys
import tempfile
from typing import Any, Dict, List, Mapping, Optional, Sequence
from zipfile import ZipFile

BRIGHT_LUMA_THRESHOLD = 160
MIN_VIDEO_FRAMES = 20
MIN_BRIGHT_RATIO = 0.0050

HOSTED_SCENARIOS: List[Dict[str, str]] = [
    {
        "title": "hosted 01 read the four work columns",
        "id": "hosted-01-four-columns",
        "checklist_row": "Read the four work columns",
        "layout": "desktop (1280x720)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 02 cross-repo health duplicates and future heartbeats",
        "id": "hosted-02-cross-repo",
        "checklist_row": "Read across repositories",
        "layout": "desktop (1280x720)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 03 unauthenticated sign-in screen",
        "id": "hosted-03-signin",
        "checklist_row": "Open the sign-in screen",
        "layout": "desktop (1280x720)",
        "receipt_kind": "zero_call_denied",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 04 invalid or expired session rejected with zero owner calls",
        "id": "hosted-04-invalid-session",
        "checklist_row": "Refuse an invalid or expired session",
        "layout": "desktop (1280x720)",
        "receipt_kind": "zero_call_denied",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 05 phone sign-out clears session and prevents further reads",
        "id": "hosted-05-phone-signout",
        "checklist_row": "Sign out on a phone",
        "layout": "mobile (390x844)",
        "receipt_kind": "phone_signout_revoked",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 06 desktop layout 1280x720",
        "id": "hosted-06-layout-desktop",
        "checklist_row": "Desktop layout (1280x720)",
        "layout": "desktop (1280x720)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 07 tablet layout 1024x768",
        "id": "hosted-07-layout-tablet",
        "checklist_row": "Tablet layout (1024x768)",
        "layout": "tablet (1024x768)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 08 phone layout 390x844",
        "id": "hosted-08-layout-phone",
        "checklist_row": "Phone layout (390x844)",
        "layout": "mobile (390x844)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 09 read paused fleet",
        "id": "hosted-09-paused-fleet",
        "checklist_row": "Read a paused fleet",
        "layout": "desktop (1280x720)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 10 read released board without dispatch controls",
        "id": "hosted-10-released-board",
        "checklist_row": "Read the released board",
        "layout": "desktop (1280x720)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 11 lose and recover browser connection",
        "id": "hosted-11-connection-recovery",
        "checklist_row": "Lose and recover the browser connection",
        "layout": "desktop (1280x720)",
        "receipt_kind": "degraded_recovered",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 12 reload after observer restart preserves snapshot and pause",
        "id": "hosted-12-observer-restart",
        "checklist_row": "Reload after an observer restart",
        "layout": "desktop (1280x720)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 13 read evidence links safely",
        "id": "hosted-13-safe-evidence-links",
        "checklist_row": "Read evidence links safely",
        "layout": "desktop (1280x720)",
        "receipt_kind": "accepted_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 14 single source fails preserves healthy source",
        "id": "hosted-14-single-source-failure",
        "checklist_row": "One source fails",
        "layout": "desktop (1280x720)",
        "receipt_kind": "single_source_failure_correlated",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
    {
        "title": "hosted 15 missing and malformed pause control fail closed",
        "id": "hosted-15-control-missing-malformed",
        "checklist_row": "Missing or malformed pause control fails closed",
        "layout": "desktop (1280x720)",
        "receipt_kind": "control_fail_closed_phases",
        "status": "implemented",
        "acceptance_spec": "specs/002-single-worker-batch-pilot/spec.md",
    },
]

_SCENARIO_BY_TITLE = {item["title"]: item for item in HOSTED_SCENARIOS}


def _load_sibling(name: str, filename: str):
    path = Path(__file__).resolve().with_name(filename)
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {path}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _specs_under(suite: Mapping[str, Any]):
    yield from suite.get("specs", [])
    for child in suite.get("suites", []):
        yield from _specs_under(child)


def _read_zip_attachment(bundle: ZipFile, attachment: Mapping[str, Any]) -> bytes:
    if attachment.get("body"):
        return base64.b64decode(attachment["body"])
    raw_path = attachment.get("path", "")
    if not raw_path:
        raise ValueError(f"Attachment missing path/body: {attachment.get('name')}")
    source = PurePosixPath(raw_path.replace("\\", "/"))
    candidates = [
        str(PurePosixPath("playwright", source.parent.name, source.name)),
        str(PurePosixPath("playwright", source.name)),
        source.name,
    ]
    names = set(bundle.namelist())
    for cand in candidates:
        if cand in names:
            return bundle.read(cand)
    matches = [n for n in names if n.endswith("/" + source.name)]
    if len(matches) == 1:
        return bundle.read(matches[0])
    raise ValueError(f"Missing zip member for attachment {attachment.get('name')}: {raw_path}")


def validate_wire_receipt(scenario_id: str, receipt: Mapping[str, Any], expected_kind: str) -> str:
    """Validate request-correlated owner receipts or zero-call proof for a hosted scenario."""
    kind = receipt.get("kind")
    if kind != expected_kind:
        raise ValueError(f"{scenario_id}: receipt kind {kind!r} != expected {expected_kind!r}")
    http_resps = receipt.get("httpResponses", [])
    owner_recs = receipt.get("ownerReceipts", [])
    if expected_kind == "accepted_correlated":
        return _validate_accepted_correlated(scenario_id, http_resps, owner_recs)
    if expected_kind == "zero_call_denied":
        if len(owner_recs) != 0:
            raise ValueError(f"{scenario_id}: denied scenario reached owner {len(owner_recs)} times")
        return f"zero owner calls (HTTP statuses: {[r.get('status') for r in http_resps]})"
    if expected_kind == "phone_signout_revoked":
        return _validate_phone_signout(scenario_id, receipt)
    if expected_kind == "degraded_recovered":
        return _validate_degraded_recovered(scenario_id, http_resps, owner_recs)
    if expected_kind == "single_source_failure_correlated":
        return _validate_single_source_failure(scenario_id, receipt)
    if expected_kind == "control_fail_closed_phases":
        return _validate_control_fail_closed_phases(scenario_id, receipt)
    raise ValueError(f"{scenario_id}: unsupported receipt kind {expected_kind!r}")


def _correlate_accepted_receipts(scenario_id: str, http_resps: Sequence[Mapping[str, Any]], owner_recs: Sequence[Mapping[str, Any]]) -> List[Mapping[str, Any]]:
    ok_reqs = [r for r in http_resps if r.get("status") == 200]
    if not ok_reqs:
        raise ValueError(f"{scenario_id}: no HTTP 200 Connect InspectBoard responses")
    by_id = {w.get("request_id"): w for w in owner_recs if w.get("request_id")}
    matched: List[Mapping[str, Any]] = []
    for req in ok_reqs:
        rid = req.get("requestId", "")
        owner = by_id.get(rid)
        if not rid or owner is None or owner.get("outcome") != "accepted" or owner.get("grpc_code") != "OK":
            raise ValueError(f"{scenario_id}: missing correlated OK owner receipt for X-Request-Id {rid!r}")
        matched.append(owner)
    return matched


def _validate_accepted_correlated(scenario_id: str, http_resps: Sequence[Mapping[str, Any]], owner_recs: Sequence[Mapping[str, Any]]) -> str:
    matched = _correlate_accepted_receipts(scenario_id, http_resps, owner_recs)
    return f"owner seq={[w.get('seq') for w in matched]} request_ids={[w.get('request_id') for w in matched]} mode={matched[-1].get('mode')!r}"


def _validate_phone_signout(scenario_id: str, receipt: Mapping[str, Any]) -> str:
    before = receipt.get("ownerCallsBeforeSignOut", 0)
    after = receipt.get("ownerCallsAfterSignOut", -1)
    status = receipt.get("postSignOutFetchStatus")
    if before < 1 or after != 0 or status != 401:
        raise ValueError(f"{scenario_id}: invalid phone sign-out receipt {receipt}")
    return f"before={before} owner calls, after_signout={after} owner calls, unauth_probe={status}"


def _validate_degraded_recovered(scenario_id: str, http_resps: Sequence[Mapping[str, Any]], owner_recs: Sequence[Mapping[str, Any]]) -> str:
    statuses = [r.get("status") for r in http_resps]
    outcomes = [w.get("outcome") for w in owner_recs]
    if statuses != [200, 503, 200] or outcomes != ["accepted", "degraded_outage", "accepted"]:
        raise ValueError(f"{scenario_id}: expected 200->503->200 recovery, got http={statuses} owner={outcomes}")
    for req, owner in zip(http_resps, owner_recs):
        if not req.get("requestId") or req.get("requestId") != owner.get("request_id"):
            raise ValueError(f"{scenario_id}: mismatched recovery request_id {req} vs {owner}")
    return f"correlated sequence {[w.get('request_id') + ':' + w.get('outcome') for w in owner_recs]}"


def _validate_single_source_failure(
    scenario_id: str, receipt: Mapping[str, Any]
) -> str:
    if "openGapOwner" in receipt:
        raise ValueError(
            f"{scenario_id}: openGapOwner shortcut is not allowed on implemented "
            "scenario"
        )
    healthy = receipt.get("healthyControl")
    failure = receipt.get("singleSourceFailure")
    if not isinstance(healthy, Mapping) or not isinstance(failure, Mapping):
        raise ValueError(
            f"{scenario_id}: missing healthyControl or singleSourceFailure phase "
            "receipt"
        )
    h_matched = _correlate_accepted_receipts(
        f"{scenario_id}.healthyControl",
        healthy.get("httpResponses", []),
        healthy.get("ownerReceipts", []),
    )
    f_matched = _correlate_accepted_receipts(
        f"{scenario_id}.singleSourceFailure",
        failure.get("httpResponses", []),
        failure.get("ownerReceipts", []),
    )
    for h_rec in h_matched:
        h_sources = {
            s.get("repository"): s.get("status", "")
            for s in h_rec.get("sources", [])
        }
        if (
            "observed" not in h_sources.get("fictional/project", "")
            or "observed" not in h_sources.get("fictional/second", "")
        ):
            raise ValueError(
                f"{scenario_id}: healthyControl sources not both observed: {h_sources}"
            )
        h_calls = h_rec.get("fake_calls", [])
        proj_ok = any(
            c.get("repository") == "fictional/project" and c.get("outcome") == "ok"
            for c in h_calls
        )
        sec_ok = any(
            c.get("repository") == "fictional/second" and c.get("outcome") == "ok"
            for c in h_calls
        )
        if not proj_ok or not sec_ok or any(c.get("outcome") != "ok" for c in h_calls):
            raise ValueError(
                f"{scenario_id}: healthyControl fake_calls invalid: {h_calls}"
            )
    stale_msg = "stale — refresh unavailable or incomplete"
    for f_rec in f_matched:
        f_sources = {
            s.get("repository"): s.get("status", "")
            for s in f_rec.get("sources", [])
        }
        if (
            "observed" not in f_sources.get("fictional/project", "")
            or stale_msg not in f_sources.get("fictional/second", "")
        ):
            raise ValueError(
                f"{scenario_id}: singleSourceFailure sources unexpected: {f_sources}"
            )
        f_calls = f_rec.get("fake_calls", [])
        proj_ok = any(
            c.get("repository") == "fictional/project" and c.get("outcome") == "ok"
            for c in f_calls
        )
        proj_bad = any(
            c.get("repository") == "fictional/project" and c.get("outcome") != "ok"
            for c in f_calls
        )
        sec_fail = any(
            c.get("repository") == "fictional/second"
            and c.get("outcome") == "failed"
            for c in f_calls
        )
        if not proj_ok or proj_bad or not sec_fail:
            raise ValueError(
                f"{scenario_id}: singleSourceFailure fake_calls invalid: {f_calls}"
            )
    h_ids = [r.get("request_id") for r in h_matched]
    f_ids = [r.get("request_id") for r in f_matched]
    return (
        f"healthy req={h_ids} (both ok) -> failure req={f_ids} "
        "(fictional/project ok, fictional/second fake failed)"
    )


def _validate_control_fail_closed_phases(
    scenario_id: str, receipt: Mapping[str, Any]
) -> str:
    if "openGapOwner" in receipt:
        raise ValueError(f"{scenario_id}: openGapOwner shortcut must be removed")
    phases = receipt.get("phases")
    if not isinstance(phases, Mapping):
        raise ValueError(f"{scenario_id}: missing phases map in control receipt")
    expected = (
        ("missing", "film-control-missing", "missing", "PAUSED — control unavailable"),
        (
            "malformed",
            "film-control-malformed",
            "malformed",
            "PAUSED — control unavailable",
        ),
        (
            "positive_released",
            "film-released",
            "released",
            "RELEASED — board remains read-only",
        ),
    )
    seen_files = set()
    summaries: list[str] = []
    for key, want_scene, want_control, want_mode in expected:
        phase = phases.get(key)
        if not isinstance(phase, Mapping):
            raise ValueError(
                f"{scenario_id}: missing required control phase {key!r}"
            )
        receipt_file = phase.get("receiptFile", "")
        if (
            not isinstance(receipt_file, str)
            or not receipt_file
            or receipt_file in seen_files
        ):
            raise ValueError(
                f"{scenario_id}: phase {key!r} must use an isolated receiptFile, "
                f"got {receipt_file!r}"
            )
        seen_files.add(receipt_file)
        if phase.get("scene") != want_scene or phase.get("control") != want_control:
            raise ValueError(
                f"{scenario_id}: phase {key!r} scene/control mismatch: "
                f"{phase.get('scene')!r}/{phase.get('control')!r}"
            )
        http_resps = phase.get("httpResponses", [])
        owner_recs = phase.get("ownerReceipts", [])
        _validate_accepted_correlated(f"{scenario_id}:{key}", http_resps, owner_recs)
        for owner in owner_recs:
            if (
                owner.get("scene") != want_scene
                or owner.get("control") != want_control
                or owner.get("mode") != want_mode
            ):
                raise ValueError(
                    f"{scenario_id}: phase {key!r} owner receipt mismatch: "
                    f"scene={owner.get('scene')!r} control={owner.get('control')!r} "
                    f"mode={owner.get('mode')!r}"
                )
        seqs = [w.get("seq") for w in owner_recs]
        summaries.append(
            f"{key}(seq={seqs}, file={receipt_file}, mode={want_mode!r})"
        )
    return "; ".join(summaries)


def _transcode_and_measure_mp4(mp4_encoder: str, src_webm: Path, mp4_path: Path, media_tool: str) -> Dict[str, Any]:
    subprocess.run(
        [
            mp4_encoder, "-v", "error", "-xerror", "-y",
            "-i", str(src_webm),
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
            str(mp4_path),
        ],
        check=True,
    )
    if not mp4_path.is_file() or mp4_path.stat().st_size == 0:
        raise ValueError(f"Empty or missing MP4 output: {mp4_path}")
    with tempfile.TemporaryDirectory(prefix="mp4-bright-") as tmp:
        gray_dir = Path(tmp)
        subprocess.run(
            [mp4_encoder, "-v", "error", "-xerror", "-i", str(mp4_path), "-pix_fmt", "gray", str(gray_dir / "frame-%06d.png")],
            check=True,
        )
        res = subprocess.run(
            [
                media_tool, "bright-ratio",
                "--min-frames", str(MIN_VIDEO_FRAMES),
                "--min-ratio", str(MIN_BRIGHT_RATIO),
                "--threshold", str(BRIGHT_LUMA_THRESHOLD),
                str(gray_dir),
            ],
            check=True, capture_output=True, text=True,
        )
        return json.loads(res.stdout)


def _extract_hosted_scenarios(archive: Path, destination: Path) -> dict[str, str]:
    receipt_summaries: dict[str, str] = {}
    seen_ids = set()
    with ZipFile(archive) as bundle:
        report = json.loads(bundle.read("report.json"))
        for suite in report["suites"]:
            for spec in _specs_under(suite):
                meta = _SCENARIO_BY_TITLE.get(spec["title"])
                if meta is None:
                    continue
                sid = meta["id"]
                results = spec.get("tests", [{}])[0].get("results", [])
                if (
                    len(results) != 1
                    or results[0].get("status") != "passed"
                    or sid in seen_ids
                ):
                    raise ValueError(
                        f"Expected exactly one passing run for hosted scenario {sid}"
                    )
                attachments = {a["name"]: a for a in results[0].get("attachments", [])}
                if "video" not in attachments or "wire-receipt" not in attachments:
                    raise ValueError(
                        f"Hosted scenario {sid} missing required video or "
                        "wire-receipt attachment"
                    )
                video_bytes = _read_zip_attachment(bundle, attachments["video"])
                if not video_bytes:
                    raise ValueError(f"Empty video attachment for {sid}")
                (destination / f"{sid}.webm").write_bytes(video_bytes)
                raw_receipt = _read_zip_attachment(bundle, attachments["wire-receipt"])
                receipt = json.loads(raw_receipt.decode("utf-8"))
                summary = validate_wire_receipt(sid, receipt, meta["receipt_kind"])
                receipt_path = destination / f"{sid}.receipt.json"
                receipt_path.write_text(
                    json.dumps(receipt, indent=2) + "\n", encoding="utf-8"
                )
                receipt_summaries[sid] = summary
                seen_ids.add(sid)

    expected_ids = {item["id"] for item in HOSTED_SCENARIOS}
    if seen_ids != expected_ids:
        missing = sorted(expected_ids - seen_ids)
        raise ValueError(f"Missing required hosted story scenario(s): {missing}")
    return receipt_summaries


def verify_hosted_archive(
    archive: Path,
    destination: Path,
    decoder: str,
    media_tool: str,
    revision: str,
    run_url: str = "",
    mp4_encoder: str = "",
    **options: Any,
) -> dict[str, Any]:
    """Export hosted story scenarios, validate receipts, decode videos, emit report."""
    revision_url: str = options.pop("revision_url", "")
    public_fixture_result: Path | None = options.pop("public_fixture_result", None)
    if options:
        raise TypeError(f"Unexpected keyword argument(s): {sorted(options)}")
    verify_mod = _load_sibling("demo_verify", "verify.py")
    destination = Path(destination)
    destination.mkdir(parents=True, exist_ok=True)
    receipt_summaries = _extract_hosted_scenarios(archive, destination)

    webm_files = [f"{item['id']}.webm" for item in HOSTED_SCENARIOS]
    manifest = verify_mod.verify_directory(
        destination,
        decoder,
        media_tool,
        webm_files,
        revision,
        run_url=run_url,
        revision_url=revision_url,
    )
    if public_fixture_result is not None:
        raw_pub = Path(public_fixture_result).read_text(encoding="utf-8")
        manifest["public_fixture"] = json.loads(raw_pub)
    for rec, meta in zip(manifest["recordings"], HOSTED_SCENARIOS):
        sid = meta["id"]
        rec["checklist_row"] = meta["checklist_row"]
        rec["layout"] = meta["layout"]
        rec["status"] = meta["status"]
        rec["acceptance_spec"] = meta["acceptance_spec"]
        rec["receipt_file"] = f"{sid}.receipt.json"
        rec["wire_receipt_summary"] = receipt_summaries[sid]
        if mp4_encoder:
            mp4_path = destination / f"{sid}.mp4"
            mp4_bright = _transcode_and_measure_mp4(
                mp4_encoder, destination / rec["video_file"], mp4_path, media_tool
            )
            rec["mp4_file"] = mp4_path.name
            rec["mp4_bytes"] = mp4_path.stat().st_size
            rec["mp4_sha256"] = hashlib.sha256(mp4_path.read_bytes()).hexdigest()
            rec["mp4_frames"] = mp4_bright["frames"]
            rec["mp4_bright_ratio_fixed"] = mp4_bright["bright_ratio_fixed"]

    manifest_path = destination / "hosted-manifest.json"
    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    (destination / "hosted-evidence-comment.md").write_text(
        render_hosted_comment(manifest), encoding="utf-8"
    )
    return manifest


def render_hosted_comment(manifest: Mapping[str, Any]) -> str:
    """Render compact GitHub proof markdown mapping every #48/#50 hosted story to MP4/GIF/Bright Ratio/wire receipt."""
    sha = manifest["commit"]
    run_url = manifest.get("run_url", "")
    commit_url = manifest.get("commit_url", "")
    if not commit_url and run_url and "/actions/runs/" in run_url and sha:
        commit_url = f"{run_url.split('/actions/runs/', 1)[0].rstrip('/')}/commit/{sha}"
    rev_cell = f"[`{sha}`]({commit_url})" if commit_url else f"`{sha}`"
    run_cell = f"[CI run]({run_url})" if run_url else "local"
    lines = [
        "<!-- hosted-board-story-proof -->",
        f"### Hosted Operating Board Proof — Revision `{sha}`",
        "",
        f"- **Tested checkout SHA**: {rev_cell} ({run_cell})",
        "- **Transport**: Real React/Connect `BoardService.InspectBoard` -> real Go `bff.ServeWithClient` -> real loopback gRPC owner",
        "",
        "| Checklist Row | Layout | Status | Acceptance spec | Bright Ratio | Media | Wire / Zero-Call Receipt |",
        "| --- | --- | --- | --- | --- | --- | --- |",
    ]
    for rec in manifest["recordings"]:
        ratio = rec.get("mp4_bright_ratio_fixed") or rec["bright_ratio_fixed"]
        frames = rec.get("mp4_frames") or rec["frames"]
        video = rec.get("mp4_file") or rec["video_file"]
        lines.append(
            f"| {rec['checklist_row']} | {rec['layout']} | `{rec['status']}` | {rec['acceptance_spec']} | "
            f"`{ratio}` ({frames}f) | `{video}`, `{rec['gif_file']}` | {rec['wire_receipt_summary']} |"
        )
    pub = manifest.get("public_fixture")
    if isinstance(pub, Mapping):
        default_run = pub.get("default_run", {})
        owner_run = pub.get("instrumented_owner_run", {})
        receipt = owner_run.get("wire_receipt", {})
        missing_cfg = pub.get("missing_config_check")
        idx_st = default_run.get("index_status")
        unauth_st = default_run.get("unauth_status")
        auth_st = default_run.get("auth_status")
        lines.extend([
            "",
            "#### Clean-Checkout Public Fixture Result "
            "(Zero Optional Flags, No Org Secrets)",
            "",
            f"- **Zero-flag default launch (`//bff/testfixture`)**: "
            f"`GET /` -> HTTP `{idx_st}`, "
            f"unauthenticated `InspectBoard` -> HTTP `{unauth_st}`, "
            f"authenticated `InspectBoard` -> HTTP `{auth_st}` "
            f"(`mode={default_run.get('mode')}`, "
            f"columns={default_run.get('columns')})",
            f"- **Instrumented fake gRPC owner receipt**: "
            f"`seq={receipt.get('seq')}`, "
            f"`request_id={receipt.get('request_id')}`, "
            f"`outcome={receipt.get('outcome')}`, "
            f"`grpc_code={receipt.get('grpc_code')}`",
        ])
        if isinstance(missing_cfg, Mapping):
            stderr_msg = missing_cfg.get("stderr", "").strip()
            lines.append(
                f"- **Missing private config (`//cmd/factoryboard`)**: "
                f"exited `{missing_cfg.get('exit_code')}` with actionable guidance "
                f"(`{stderr_msg}`)"
            )
    return "\n".join(lines) + "\n"


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("destination", type=Path)
    parser.add_argument("--decoder", required=True)
    parser.add_argument("--media-tool", default="")
    parser.add_argument("--revision", default="")
    parser.add_argument("--revision-url", default="")
    parser.add_argument("--run-url", default="")
    parser.add_argument("--mp4-encoder", default="")
    parser.add_argument("--public-fixture-result", type=Path, default=None)
    args = parser.parse_args(argv)
    verify_mod = _load_sibling("demo_verify", "verify.py")
    sha = args.revision or subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    verify_hosted_archive(
        args.archive,
        args.destination,
        args.decoder,
        verify_mod._resolve_media_tool(args.media_tool),
        sha,
        run_url=args.run_url,
        mp4_encoder=args.mp4_encoder,
        revision_url=args.revision_url,
        public_fixture_result=args.public_fixture_result,
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
