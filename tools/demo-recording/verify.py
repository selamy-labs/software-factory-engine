"""Verify demo recordings, measure FFmpeg Bright Ratio, convert GIFs, and emit comment markdown."""
import argparse
import hashlib
import json
import math
from pathlib import Path
import subprocess
import tempfile

BRIGHT_LUMA_THRESHOLD = 160
MIN_VIDEO_FRAMES = 20
MIN_BRIGHT_RATIO = 0.0050
CAST_RENDER_FPS = 2
COMMENT_MARKER = "<!-- factory-demo-evidence -->"

SCENARIO_METADATA = {
    "board-paused": (
        "Signs in with operator token; renders PAUSED mode, 4 columns, stale pinned observation notice, and escaped XSS title",
        "bff.ServeWithClient -> boardGRPCServer (127.0.0.1 gRPC) -> core.OpenObserverService (unavailable{} GitHub API)",
    ),
    "board-denied": (
        "Rejects invalid operator token; renders typed access-rejected alert without exposing board columns",
        "bff.ServeWithClient -> Connect auth interceptor / boardGRPCServer -> core.Service.AuthorizeOperator",
    ),
    "board-mobile": (
        "Renders 390x844 mobile viewport without horizontal overflow; sign-out clears private observations",
        "bff.ServeWithClient -> boardGRPCServer (127.0.0.1 gRPC) -> core.OpenObserverService",
    ),
    "board-outage": (
        "Stops gRPC fixture mid-session; displays outage alert while retaining last received board view",
        "bff.ServeWithClient -> stopped boardGRPCServer (gRPC Unavailable -> Connect Unavailable)",
    ),
    "cli": (
        "Records 14 paced factoryctl PTY calls: auth/loopback refusals, submit admit/idempotency/conflict, settled SUCCEEDED + artifacts, policy rejection",
        "factoryctl -> core/e2etestdaemon (FactoryService Core gRPC) + isolated synthetic launcher",
    ),
    "film-signin": (
        "Renders initial unauthenticated Sign-In screen with token-in-memory notice and read-only footer",
        "bff.ServeWithClient static assets -> web/app SignIn surface (no RPC before sign-in)",
    ),
    "film-populated-paused": (
        "Renders PAUSED operating board with all 4 columns populated (queue, worker status, PR in review, Done today merged SHA)",
        "bff.ServeWithClient --scene=film-populated -> boardGRPCServer -> core.OpenObserverService (in-memory store, unavailable{})",
    ),
    "film-released-readonly": (
        "Renders RELEASED - board remains read-only banner with fresh source timestamp and populated 4 columns",
        "bff.ServeWithClient --scene=film-released -> boardGRPCServer -> core.OpenObserverService (in-memory MODE_RELEASED, nil executor)",
    ),
    "film-tablet-grid": (
        "Renders 1024x768 responsive 2-column tablet grid layout with populated workflow cards",
        "bff.ServeWithClient --scene=film-populated -> boardGRPCServer -> core.OpenObserverService",
    ),
    "board-walkthrough-desktop": (
        "Walks desktop Sign-In recovery, PAUSED triage, stale degraded retention, RELEASED read-only view, and sign-out",
        "bff.ServeWithClient -> boardGRPCServer -> core.OpenObserverService (isolated loopback restarts)",
    ),
    "board-walkthrough-phone": (
        "Walks 390x844 phone grid, live BFF outage observation retention, restarted token rotation recovery, and re-auth",
        "bff.ServeWithClient -> boardGRPCServer -> core.OpenObserverService (mobile viewport)",
    ),
    "cli-walkthrough": (
        "Captioned 4-chapter factoryctl walkthrough: guardrails, admit/idempotency, artifacts, semantic failure & policy recovery",
        "factoryctl -> core/e2etestdaemon (FactoryService Core gRPC) + passing & failing synthetic launchers",
    ),
    "board-walkthrough": (
        "Captioned Operating Board web walkthrough across desktop, tablet, phone, stale degraded retention & outage recovery",
        "web/app React/Connect SPA -> bff.ServeWithClient -> boardGRPCServer -> core.OpenObserverService",
    ),
    "software-factory-walkthrough": (
        "Full-length multi-role Software Factory editorial cut linking CLI, Operating Board desktop/tablet/phone, and explicit gaps",
        "factoryctl + core/e2etestdaemon + web/app -> bff.ServeWithClient -> boardGRPCServer -> core.OpenObserverService",
    ),
    "gap-cross-repo-stale-readiness": (
        "Renders multi-repository source strip, stale-worker heartbeat, pending check indicators, and stale snapshot retention",
        "bff.ServeWithClient --scene=film-multi-repo / --scene=film-stale -> boardGRPCServer -> core.OpenObserverService",
    ),
    "gap-board-reload-restart": (
        "Demonstrates browser reload clearing tab-memory token and restarted Core/BFF rejecting stale token before re-auth recovery",
        "bff.ServeWithClient -> restarted boardGRPCServer on loopback port -> core.OpenObserverService",
    ),
    "gap-cli-restart-reopen": (
        "Restarts isolated e2etestdaemon on same state-dir; stale token fails Unauthenticated, fresh core.token reopens items/job-1 & manifest",
        "factoryctl -> restarted core/e2etestdaemon (FactoryService over persistent state-dir)",
    ),
    "gap-cli-formats-rejections": (
        "Demonstrates CLI job-format boundaries (gRPC protojson/base64 vs admit/park usage), InvalidArgument, malformed token, and missing epoch NotFound",
        "factoryctl (admit/park/status/result/submit) -> core/e2etestdaemon",
    ),
}


def validate_cast(media):
    with media.open(encoding="utf-8") as stream:
        header = json.loads(next(stream))
        if header.get("version") != 2 or not all(isinstance(header.get(key), int) and header[key] > 0 for key in ("width", "height")):
            raise ValueError("Expected an asciinema v2 terminal recording")
        previous = 0
        output = []
        for line in stream:
            ts, event, text = json.loads(line)
            if not isinstance(ts, (int, float)) or not math.isfinite(ts) or ts < previous or event != "o" or not isinstance(text, str):
                raise ValueError("Invalid terminal output event")
            previous = ts
            output.append(text)
        if not any(part.strip() for part in output) or previous <= 0:
            raise ValueError("Recording contains no timed command output")


def _resolve_media_tool(explicit):
    if explicit:
        path = Path(explicit)
    else:
        repo_root = Path(__file__).resolve().parents[2]
        path = repo_root / "bazel-bin/tools/demo-recording/media/media_/media"
    if not path.is_file():
        raise FileNotFoundError(f"Media tool not found: {path}")
    return str(path)


def _run_json(cmd):
    res = subprocess.run(cmd, check=True, capture_output=True, text=True)
    return json.loads(res.stdout)


def _render_cast_to_webm(decoder, media_tool, cast_path, webm_path):
    with tempfile.TemporaryDirectory(prefix="cast-render-") as tmp:
        mjpeg_path = Path(tmp) / f"{cast_path.stem}.mjpeg"
        _run_json([media_tool, "render-cast", "--fps", str(CAST_RENDER_FPS), str(cast_path), str(mjpeg_path)])
        subprocess.run(
            [
                decoder,
                "-v", "error", "-xerror", "-y",
                "-f", "image2pipe", "-r", str(CAST_RENDER_FPS), "-vcodec", "mjpeg",
                "-i", str(mjpeg_path),
                "-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-pix_fmt", "yuv420p",
                str(webm_path),
            ],
            check=True,
        )


def _verify_and_convert_video(decoder, media_tool, video_path, gif_path, delay_cs):
    # Full VP9/WebM decode validation across the finished video before measurement.
    subprocess.run(
        [decoder, "-v", "error", "-xerror", "-i", str(video_path), "-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-f", "webm", "-y", "/dev/null"],
        check=True,
    )
    with tempfile.TemporaryDirectory(prefix="demo-verify-") as tmp:
        root = Path(tmp)
        gray_dir = root / "gray"
        color_dir = root / "color"
        gray_dir.mkdir()
        color_dir.mkdir()

        # Decode every video frame to 8-bit grayscale via FFmpeg and measure luma >= 160.
        subprocess.run(
            [decoder, "-v", "error", "-xerror", "-i", str(video_path), "-pix_fmt", "gray", str(gray_dir / "frame-%06d.png")],
            check=True,
        )
        bright = _run_json([
            media_tool, "bright-ratio",
            "--min-frames", str(MIN_VIDEO_FRAMES),
            "--min-ratio", str(MIN_BRIGHT_RATIO),
            "--threshold", str(BRIGHT_LUMA_THRESHOLD),
            str(gray_dir),
        ])

        # Decode color frames from the same finished recording and build/verify its animated GIF.
        subprocess.run(
            [decoder, "-v", "error", "-xerror", "-i", str(video_path), "-vf", "scale=min(800\\,iw):-2", str(color_dir / "frame-%06d.png")],
            check=True,
        )
        _run_json([
            media_tool, "frames-to-gif",
            "--out", str(gif_path),
            "--delay-cs", str(delay_cs),
            "--min-frames", str(MIN_VIDEO_FRAMES),
            str(color_dir),
        ])
        gif_stats = _run_json([
            media_tool, "verify-gif",
            "--min-frames", str(MIN_VIDEO_FRAMES),
            str(gif_path),
        ])
        return bright, gif_stats


def _sha256(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def derive_revision_url(revision, run_url="", explicit_url=""):
    if explicit_url:
        return explicit_url
    if run_url and "/actions/runs/" in run_url and revision:
        base = run_url.split("/actions/runs/", 1)[0].rstrip("/")
        return f"{base}/commit/{revision}"
    return ""


def render_comment(manifest, artifact_url="", prior_evidence=""):
    sha = manifest["commit"]
    run_url = manifest.get("run_url", "")
    commit_url = manifest.get("commit_url") or derive_revision_url(sha, run_url)
    rev_cell = f"[`{sha}`]({commit_url})" if commit_url else f"`{sha}`"
    run_cell = f"[CI run]({run_url})" if run_url else "local"
    lines = [
        COMMENT_MARKER,
        f"### Demo Evidence — Revision `{sha}`",
        "",
        f"- **Tested revision**: {rev_cell}",
        f"- **Run**: {run_cell}",
        "- **Feature-to-scene index**: `feature-scene-map.md` (lists every user story, failure/recovery chapter, assertion, and explicit gap)",
    ]
    if artifact_url:
        lines.append(f"- **Uploaded recording artifact bundle**: [{artifact_url}]({artifact_url})")
    lines.extend([
        "- **Bright Ratio definition**: FFmpeg full-video decode to 8-bit grayscale (`pixels(luma >= 160) / total_pixels`), requiring `>= 20` frames and ratio `>= 0.0050`.",
        "",
        "| Scenario | Visible Outcome | Tested Revision | Run | Backend Exercised | Bright Ratio | Playable Recording | Animated GIF |",
        "| --- | --- | --- | --- | --- | --- | --- | --- |",
    ])
    for rec in manifest["recordings"]:
        playable = rec["file"] if rec["file"] == rec["video_file"] else f"{rec['file']}, {rec['video_file']}"
        lines.append(
            f"| `{rec['scenario']}` | {rec['visible_outcome']} | {rev_cell} | {run_cell} | "
            f"{rec['backend']} | `{rec['bright_ratio_fixed']}` ({rec['frames']} frames) | "
            f"`{playable}` | ![{rec['scenario']}]({rec['gif_file']}) (`{rec['gif_file']}`) |"
        )
    if prior_evidence.strip():
        lines.extend(["", "#### Earlier Tested Revisions (Preserved)", "", prior_evidence.strip()])
    chapters = manifest.get("chapters", [])
    if chapters:
        lines.extend(["", "#### Individual Walkthrough Chapters & Previews", "", "| Chapter | Title | Timestamp | Chapter GIF | Features Covered |", "| --- | --- | --- | --- | --- |"])
        for ch in chapters:
            gif_cell = f"![{ch['id']}](chapters/{ch['gif_file']}) (`chapters/{ch['gif_file']}`)" if ch.get("gif_file") else "-"
            feats = ", ".join(f"`{f}`" for f in ch.get("features", []))
            lines.append(f"| `{ch['id']}` | {ch['title']} | `{ch['timestamp_range']}` | {gif_cell} | {feats} |")
    return "\n".join(lines) + "\n"


def _strip_existing_marker(text):
    return "\n".join(line for line in text.splitlines() if line.strip() != COMMENT_MARKER)


def verify_directory(
    directory,
    decoder,
    media_tool,
    files,
    revision,
    run_url="",
    artifact_url="",
    comment_out=None,
    prior_evidence_path=None,
    **options,
):
    revision_url = options.pop("revision_url", "")
    if options:
        unexpected = ", ".join(sorted(options))
        raise TypeError(f"Unexpected keyword argument(s): {unexpected}")
    records = []
    for name in files:
        path = directory / name
        if path.is_symlink() or not path.is_file() or not path.stat().st_size:
            raise ValueError(f"Missing recording: {name}")
        scenario = path.stem
        if path.suffix == ".cast":
            validate_cast(path)
            video_path = directory / f"{scenario}.webm"
            _render_cast_to_webm(decoder, media_tool, path, video_path)
            delay_cs = max(2, 100 // CAST_RENDER_FPS)
        elif path.suffix == ".webm":
            video_path = path
            delay_cs = 20 if scenario.endswith("-walkthrough") else 4
        else:
            raise ValueError(f"Unsupported recording: {name}")

        gif_path = directory / f"{scenario}.gif"
        bright, gif_stats = _verify_and_convert_video(decoder, media_tool, video_path, gif_path, delay_cs)
        outcome, backend = SCENARIO_METADATA.get(
            scenario,
            (f"Verified demo scenario {scenario}", "Synthetic isolated fixture backend"),
        )
        records.append({
            "scenario": scenario,
            "file": name,
            "bytes": path.stat().st_size,
            "sha256": _sha256(path),
            "video_file": video_path.name,
            "video_bytes": video_path.stat().st_size,
            "video_sha256": _sha256(video_path),
            "gif_file": gif_path.name,
            "gif_bytes": gif_path.stat().st_size,
            "gif_sha256": _sha256(gif_path),
            "gif_frames": gif_stats["frames"],
            "frames": bright["frames"],
            "bright_pixels": bright["bright_pixels"],
            "total_pixels": bright["total_pixels"],
            "bright_ratio": bright["bright_ratio"],
            "bright_ratio_fixed": bright["bright_ratio_fixed"],
            "visible_outcome": outcome,
            "backend": backend,
        })

    commit_url = derive_revision_url(
        revision, run_url=run_url, explicit_url=revision_url
    )
    manifest = {
        "commit": revision,
        "commit_url": commit_url,
        "run_kind": "CI" if run_url else "local",
        "run_url": run_url,
        "comment_file": "demo-evidence-comment.md",
        "recordings": records,
    }
    (directory / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    prior_text = ""
    if prior_evidence_path:
        prior_text = _strip_existing_marker(prior_evidence_path.read_text(encoding="utf-8"))
    comment_target = comment_out or (directory / "demo-evidence-comment.md")
    comment_target.write_text(render_comment(manifest, artifact_url=artifact_url, prior_evidence=prior_text), encoding="utf-8")
    return manifest


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("directory", type=Path)
    parser.add_argument("--decoder", required=True)
    parser.add_argument("--media-tool", default="")
    parser.add_argument("--revision", default="")
    parser.add_argument("--revision-url", default="")
    parser.add_argument("--run-url", default="")
    parser.add_argument("--artifact-url", default="")
    parser.add_argument("--comment-out", type=Path, default=None)
    parser.add_argument("--prior-evidence", type=Path, default=None)
    parser.add_argument("files", nargs="+")
    args = parser.parse_args()
    sha = args.revision or subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    verify_directory(
        args.directory,
        args.decoder,
        _resolve_media_tool(args.media_tool),
        args.files,
        sha,
        run_url=args.run_url,
        artifact_url=args.artifact_url,
        comment_out=args.comment_out,
        prior_evidence_path=args.prior_evidence,
        revision_url=args.revision_url,
    )


if __name__ == "__main__":
    main()
