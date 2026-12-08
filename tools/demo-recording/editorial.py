"""Compose Factory-styled app walkthroughs, full editorial cut, chapter GIFs, and feature map."""
import argparse
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
from typing import Dict, List, Mapping, Optional, Sequence

EDITORIAL_FPS = 5
FRAME_WIDTH = 1280
FRAME_HEIGHT = 720
MIN_CHAPTER_GIF_FRAMES = 20

GAP_CHAPTER = {
    "id": "chapter-gap-inventory",
    "kind": "card",
    "badge": "GAPS & BOUNDARIES",
    "title": "Explicit Unimplemented & Held Scope (Transparent Preview)",
    "role_handoff": "Pilot Blockers, Governance & Missing Screens",
    "caption": "Preview publishes all verified surfaces alongside explicit blockers before M1 sign-off.",
    "card_frames": 22,
    "bullets": [
        "Cloud Batch requires private deployment configuration",
        "The browser board shows read-only observations",
        "Remote cache settings are supplied by each operator",
        "Live GitHub and object-store actions require private credentials",
        "MISSING UI: No board intake submit, pause/release toggle, log viewer, or cost page",
    ],
    "features": ["001-US3", "002-US1", "002-US2", "002-US3", "002-US4", "002-US5", "003-US1..3", "004-A03"],
}

INTRO_CHAPTER = {
    "id": "chapter-goal-opening",
    "kind": "card",
    "badge": "GOAL / MULTI-ROLE",
    "title": "Software Factory: From Contract Intake to Read-Only Triage",
    "role_handoff": "Operator -> Core gRPC -> Worker -> Publisher/Critic -> Board UI",
    "caption": "Walks native factoryctl gRPC automation and real Operating Board Connect UI across desktop & phone.",
    "card_frames": 20,
    "bullets": [
        "App 1 (CLI): factoryctl submit/status/result over loopback gRPC + core.token",
        "App 2 (Web): React/Connect SPA over BFF -> loopback gRPC BoardService",
        "Includes semantic failure inspection, policy rejection, stale source & outage recovery",
    ],
    "features": ["001-US2", "002-Local-Pilot-Auth", "004-AS1"],
}


def _load_sibling(name: str, filename: str):
    path = Path(__file__).resolve().with_name(filename)
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {path}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _extract_png_frames(decoder: str, video_path: Path, out_dir: Path, fps: int) -> Path:
    out_dir.mkdir(parents=True, exist_ok=True)
    subprocess.run(
        [decoder, "-v", "error", "-xerror", "-i", str(video_path), "-r", str(fps), str(out_dir / "frame-%06d.png")],
        check=True,
    )
    return out_dir


def _encode_mjpeg_to_webm(decoder: str, mjpeg_path: Path, webm_path: Path, fps: int) -> None:
    subprocess.run(
        [
            decoder, "-v", "error", "-xerror", "-y",
            "-f", "image2pipe", "-r", str(fps), "-vcodec", "mjpeg",
            "-i", str(mjpeg_path),
            "-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-pix_fmt", "yuv420p",
            str(webm_path),
        ],
        check=True,
    )


def _cli_chapters(cast_path: Path, raw_chapters: Sequence[Mapping[str, object]], chapter_gif_dir: Optional[Path] = None) -> List[dict]:
    built = []
    for ch in raw_chapters:
        entry = {
            "id": ch["id"],
            "kind": "cast",
            "badge": ch["badge"],
            "title": ch["title"],
            "role_handoff": ch["role_handoff"],
            "caption": ch["caption"],
            "card_frames": 10,
            "cast_path": str(cast_path),
            "start_sec": ch["start_sec"],
            "end_sec": ch["end_sec"],
            "features": ch["features"],
        }
        if chapter_gif_dir is not None:
            entry["gif_out"] = str(chapter_gif_dir / f"{ch['id']}.gif")
        built.append(entry)
    return built


def _board_chapters(frame_dirs: Mapping[str, Path], chapter_gif_dir: Optional[Path] = None) -> List[dict]:
    defs = [
        ("chapter-board-signin", "film-signin", "WEB / SIGN-IN", "Board Chapter 1: In-memory token boundary & Sign-In", "Operator -> Connect BFF Static Shell", "Token stays in tab memory; read-only footer forbids worker launch or fleet release.", False, ["004-AS1"], []),
        ("chapter-board-paused-triage", "film-populated-paused", "PAUSED / DESKTOP", "Board Chapter 2: Safety-first PAUSED 4-column workflow", "Operator -> Worker -> Publisher -> Reviewer", "Shows PAUSED amber banner, worker heartbeat, PR #204 review state & PR #203 merged SHA.", False, ["004-AS2"], []),
        ("chapter-board-desktop-lifecycle", "board-walkthrough-desktop", "DESKTOP / RECOVERY", "Board Chapter 3: Auth rejection, stale retention & RELEASED flow", "Core Observer -> Connect BFF -> React SPA", "Rejects bad token, tolerates stale degraded snapshot, then recovers as RELEASED.", False, ["004-AS1", "004-AS2", "004-AS3", "004-AS4"], []),
        ("chapter-board-released-handoff", "film-released-readonly", "RELEASED / READ-ONLY", "Board Chapter 4: RELEASED banner & fresh RFC3339 timestamp", "Controller Released -> Read-Only Projection", "Confirms RELEASED banner while board stays strictly observation-only.", False, ["004-AS4", "002-US1"], []),
        ("chapter-board-tablet", "film-tablet-grid", "TABLET 1024x768", "Board Chapter 5: Responsive 2-column tablet layout", "Desktop -> Tablet Responsive CSS Grid", "Adapts seamlessly to 2-column grid at 1024x768 with legible cards.", False, ["004-AS5"], []),
        ("chapter-board-phone-recovery", "board-walkthrough-phone", "PHONE 390x844", "Board Chapter 6: Mobile view, outage retention & restart recovery", "Stopped BFF -> Retained View -> Fresh Core Token", "Mobile stacks cleanly without overflow, keeps stale view in outage & re-auths on restart.", True, ["004-AS6"], [
            "Zero horizontal overflow on 390x844 mobile viewport",
            "Stops BFF mid-session -> retains view with outage alert",
            "Restarts BFF with fresh core.token -> re-auth restores live view",
        ]),
    ]
    built = []
    for cid, key, badge, title, handoff, caption, is_phone, feats, bullets in defs:
        entry = {
            "id": cid, "kind": "frames", "badge": badge, "title": title,
            "role_handoff": handoff, "caption": caption, "card_frames": 12,
            "hold_end_frames": 10, "frames_dir": str(frame_dirs[key]),
            "phone_frame": is_phone, "features": feats, "bullets": bullets,
        }
        if chapter_gif_dir is not None:
            entry["gif_out"] = str(chapter_gif_dir / f"{cid}.gif")
        built.append(entry)
    return built


def _run_compose(media_tool: str, work_dir: Path, name: str, storyboard: dict, decoder: str, out_dir: Path, min_gif_frames: int) -> dict:
    sb_path = work_dir / f"{name}.storyboard.json"
    sb_path.write_text(json.dumps(storyboard, indent=2), encoding="utf-8")
    mjpeg_path = work_dir / f"{name}.mjpeg"
    res = subprocess.run(
        [media_tool, "compose-editorial", "--min-gif-frames", str(min_gif_frames), "--out", str(mjpeg_path), str(sb_path)],
        check=True, capture_output=True, text=True,
    )
    report = json.loads(res.stdout)
    _encode_mjpeg_to_webm(decoder, mjpeg_path, out_dir / f"{name}.webm", storyboard["fps"])
    return report


def build_editorial_suite(
    output_dir: Path,
    decoder: str,
    media_tool: str,
    revision: str,
    run_url: str = "",
    artifact_url: str = "",
    prior_evidence_path: Optional[Path] = None,
    min_gif_frames: int = MIN_CHAPTER_GIF_FRAMES,
    width: int = FRAME_WIDTH,
    height: int = FRAME_HEIGHT,
    **options,
) -> dict:
    """Compose CLI, Board, and full Software Factory editorial cuts, GIFs, Bright Ratios, and feature map."""
    revision_url = options.pop("revision_url", "")
    if options:
        unexpected = ", ".join(sorted(options))
        raise TypeError(f"Unexpected keyword argument(s): {unexpected}")
    verify_mod = _load_sibling("demo_verify", "verify.py")
    feature_mod = _load_sibling("demo_feature_map", "feature_map.py")

    film_dir = output_dir / "film-scenes"
    cast_path = output_dir / "cli.cast"
    cli_chapters_path = output_dir / "cli-chapters.json"
    cli_chapters_raw = json.loads(cli_chapters_path.read_text(encoding="utf-8"))["chapters"]
    chapters_dir = output_dir / "chapters"
    chapters_dir.mkdir(parents=True, exist_ok=True)

    with tempfile.TemporaryDirectory(prefix="editorial-compose-") as tmp_str:
        work_dir = Path(tmp_str)
        frame_dirs: Dict[str, Path] = {}
        for clip in ("film-signin", "film-populated-paused", "board-walkthrough-desktop", "film-released-readonly", "film-tablet-grid", "board-walkthrough-phone"):
            frame_dirs[clip] = _extract_png_frames(decoder, film_dir / f"{clip}.webm", work_dir / f"frames-{clip}", EDITORIAL_FPS)

        cli_story = {
            "title": "Software Factory CLI Walkthrough",
            "fps": EDITORIAL_FPS, "width": width, "height": height,
            "chapters": [
                {**INTRO_CHAPTER, "id": "cli-intro", "title": "Operator CLI Walkthrough: Native Core gRPC", "card_frames": 15},
                *_cli_chapters(cast_path, cli_chapters_raw),
                {**GAP_CHAPTER, "id": "cli-gaps", "card_frames": 15},
            ],
        }
        board_story = {
            "title": "Operating Board Web Walkthrough",
            "fps": EDITORIAL_FPS, "width": width, "height": height,
            "chapters": [
                {**INTRO_CHAPTER, "id": "board-intro", "title": "Operating Board Walkthrough: Read-Only Multi-Role UI", "card_frames": 15},
                *_board_chapters(frame_dirs),
                {**GAP_CHAPTER, "id": "board-gaps", "card_frames": 15},
            ],
        }
        full_story = {
            "title": "Software Factory End-to-End Product Walkthrough",
            "fps": EDITORIAL_FPS, "width": width, "height": height,
            "chapters": [
                {**INTRO_CHAPTER, "gif_out": str(chapters_dir / "chapter-goal-opening.gif")},
                *_cli_chapters(cast_path, cli_chapters_raw, chapters_dir),
                *_board_chapters(frame_dirs, chapters_dir),
                {**GAP_CHAPTER, "gif_out": str(chapters_dir / "chapter-gap-inventory.gif")},
            ],
        }
        _run_compose(media_tool, work_dir, "cli-walkthrough", cli_story, decoder, output_dir, min_gif_frames)
        _run_compose(media_tool, work_dir, "board-walkthrough", board_story, decoder, output_dir, min_gif_frames)
        full_report = _run_compose(media_tool, work_dir, "software-factory-walkthrough", full_story, decoder, output_dir, min_gif_frames)

    all_files = [
        "board-paused.webm", "board-denied.webm", "board-mobile.webm", "board-outage.webm",
        "cli.cast", "cli-walkthrough.webm", "board-walkthrough.webm", "software-factory-walkthrough.webm",
    ]
    manifest = verify_mod.verify_directory(
        output_dir, decoder, media_tool, all_files, revision,
        run_url=run_url, artifact_url=artifact_url, prior_evidence_path=prior_evidence_path,
        revision_url=revision_url,
    )
    manifest["chapters"] = full_report["chapters"]
    manifest["feature_map_file"] = "feature-scene-map.md"
    (output_dir / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")

    prior_text = ""
    if prior_evidence_path:
        prior_text = verify_mod._strip_existing_marker(prior_evidence_path.read_text(encoding="utf-8"))
    (output_dir / "demo-evidence-comment.md").write_text(
        verify_mod.render_comment(manifest, artifact_url=artifact_url, prior_evidence=prior_text),
        encoding="utf-8",
    )
    (output_dir / "feature-scene-map.md").write_text(
        feature_mod.render_feature_scene_map(manifest, chapters=full_report["chapters"], run_url=run_url, revision_url=revision_url),
        encoding="utf-8",
    )
    return manifest


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("directory", type=Path)
    parser.add_argument("--decoder", required=True)
    parser.add_argument("--media-tool", default="")
    parser.add_argument("--revision", default="")
    parser.add_argument("--revision-url", default="")
    parser.add_argument("--run-url", default="")
    parser.add_argument("--artifact-url", default="")
    parser.add_argument("--prior-evidence", type=Path, default=None)
    args = parser.parse_args()
    verify_mod = _load_sibling("demo_verify", "verify.py")
    sha = args.revision or subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    build_editorial_suite(
        args.directory, args.decoder, verify_mod._resolve_media_tool(args.media_tool),
        sha, run_url=args.run_url, artifact_url=args.artifact_url, prior_evidence_path=args.prior_evidence,
        revision_url=args.revision_url,
    )


if __name__ == "__main__":
    main()
