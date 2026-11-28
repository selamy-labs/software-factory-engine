"""Record & verify remaining reproducible CLI/board feature gaps using real clients and synthetic fixtures."""
import argparse
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
from typing import Dict, List, Mapping, Optional, Sequence


def _load_sibling(name: str, filename: str):
    path = Path(__file__).resolve().with_name(filename)
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {path}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def record_gap_cli_scenarios(
    output_dir: Path,
    env: Optional[Mapping[str, str]] = None,
    repo_root: Optional[Path] = None,
) -> List[Path]:
    """Record reproducible missing CLI features (daemon restart/reopen + job formats & rejections)."""
    cli_mod = _load_sibling("cli_demo", "cli.py")
    base_env = os.environ if env is None else env
    root = repo_root or Path(__file__).resolve().parents[2]
    factoryctl, daemon_bin, profile, test_launcher = cli_mod.resolve_paths(base_env, root)
    output_dir = Path(output_dir)
    output_dir.mkdir(parents=True, exist_ok=True)

    with tempfile.TemporaryDirectory(prefix="factory-cli-gaps-") as tmp_str:
        work_dir = Path(tmp_str)
        os.chmod(work_dir, 0o700)
        child_env = cli_mod.clean_child_env(base_env, work_dir)
        bundle, base_sha = cli_mod.create_synthetic_bundle(work_dir)
        launcher = test_launcher or cli_mod.write_synthetic_launcher(work_dir)
        short_token_file = work_dir / "short.token"
        short_token_file.write_text("short\n", encoding="utf-8")
        short_token_file.chmod(0o600)

        restart_dir = work_dir / "state-restart"
        proc = proc2 = fmt_proc = None
        try:
            proc, ep1, tf1 = cli_mod.start_daemon(daemon_bin, restart_dir, launcher, bundle, base_sha, profile, child_env)
            old_token = tf1.read_text(encoding="utf-8").strip()
            old_token_file = work_dir / "old-restart.token"
            old_token_file.write_text(old_token + "\n", encoding="utf-8")
            old_token_file.chmod(0o600)

            restart_events: List[list] = [[0.01, "o", "# Gap Shot: Core Daemon Restart & Token-Rotated Item Reopen\r\n"]]
            t = 1.21
            ctl = str(factoryctl)
            sub_flags = [
                "--key", "gap-restart-1", "--repository", cli_mod.REPOSITORY,
                "--issue", "42", "--label", "factory", "--model-key", cli_mod.ALLOWED_MODEL_KEY, "--requester", "fixture:gap",
            ]
            t = cli_mod.record_command(restart_events, t, f"factoryctl submit --endpoint $ENDPOINT --token-file $TOKEN_FILE {' '.join(sub_flags)}", [ctl, "submit", "--endpoint", ep1, "--token-file", str(tf1), *sub_flags], child_env, True, ["OUTCOME_ADMITTED", "items/job-1"], cli_mod.COMMAND_DWELL_S)
            cli_mod._wait_for_job_outcome(factoryctl, ep1, tf1, child_env, ("OUTCOME_SUCCEEDED",), ("OUTCOME_INFRA_FAILURE", "OUTCOME_SEMANTIC_FAILURE"))
            t = cli_mod.record_command(restart_events, t, "factoryctl status --endpoint $ENDPOINT --token-file $TOKEN_FILE --name items/job-1", [ctl, "status", "--endpoint", ep1, "--token-file", str(tf1), "--name", "items/job-1"], child_env, True, ["items/job-1", "OUTCOME_SUCCEEDED"], cli_mod.SECTION_DWELL_S)
            cli_mod.stop_process(proc)
            proc = None

            proc2, ep2, tf2 = cli_mod.start_daemon(daemon_bin, restart_dir, launcher, bundle, base_sha, profile, child_env)
            fresh_token = tf2.read_text(encoding="utf-8").strip()
            restart_events.append([round(t, 6), "o", "\r\n# --- Daemon restarted on same --state-dir; core.token rotated ---\r\n"])
            t = round(t + 1.0, 6)
            t = cli_mod.record_command(restart_events, t, "factoryctl status --endpoint $RESTARTED_ENDPOINT --token-file $OLD_TOKEN_FILE --name items/job-1", [ctl, "status", "--endpoint", ep2, "--token-file", str(old_token_file), "--name", "items/job-1"], child_env, False, ["Unauthenticated"], cli_mod.COMMAND_DWELL_S)
            t = cli_mod.record_command(restart_events, t, "factoryctl status --endpoint $RESTARTED_ENDPOINT --token-file $FRESH_TOKEN_FILE --name items/job-1", [ctl, "status", "--endpoint", ep2, "--token-file", str(tf2), "--name", "items/job-1"], child_env, True, ["items/job-1", "OUTCOME_SUCCEEDED"], cli_mod.COMMAND_DWELL_S)
            t = cli_mod.record_command(restart_events, t, "factoryctl result --endpoint $RESTARTED_ENDPOINT --token-file $FRESH_TOKEN_FILE --name items/job-1 --epoch 1 --artifact manifest", [ctl, "result", "--endpoint", ep2, "--token-file", str(tf2), "--name", "items/job-1", "--epoch", "1", "--artifact", "manifest"], child_env, True, ["content"], cli_mod.FINAL_HOLD_S)
            restart_events.append([round(t, 6), "o", ""])
            cli_mod.assert_no_secrets(restart_events, [old_token, fresh_token])
            restart_cast = output_dir / "gap-cli-restart-reopen.cast"
            cli_mod._write_cast_atomic(restart_cast, {
                "version": 2, "width": cli_mod.COLS, "height": cli_mod.ROWS,
                "timestamp": int(time.time()), "duration": round(t, 6),
                "title": "Software Factory CLI Core Daemon Restart & Token-Rotated Reopen",
                "timing_normalization": f"Virtual dwell {cli_mod.COMMAND_DWELL_S}s/{cli_mod.SECTION_DWELL_S}s/{cli_mod.FINAL_HOLD_S}s; PTY intact.",
            }, restart_events)

            fmt_proc, fep, ftf = cli_mod.start_daemon(daemon_bin, work_dir / "state-formats", launcher, bundle, base_sha, profile, child_env)
            fmt_secret = ftf.read_text(encoding="utf-8").strip()
            fmt_events: List[list] = [[0.01, "o", "# Gap Shot: CLI Job Formats (gRPC vs admit/park) & Remaining Rejections\r\n"]]
            t2 = 1.21
            for disp, argv, zero, need, dwell in (
                ("factoryctl", [ctl], False, ["factoryctl admit", "factoryctl park"], cli_mod.COMMAND_DWELL_S),
                ("factoryctl admit --repository example-partner/platform --issue 42 --model-key $MODEL_KEY", [ctl, "admit", "--repository", cli_mod.REPOSITORY, "--issue", "42", "--model-key", cli_mod.ALLOWED_MODEL_KEY], False, ["--state-bucket"], cli_mod.COMMAND_DWELL_S),
                ("factoryctl status --endpoint $ENDPOINT --token-file $SHORT_TOKEN_FILE --name items/job-1", [ctl, "status", "--endpoint", fep, "--token-file", str(short_token_file), "--name", "items/job-1"], False, ["invalid authorization token"], cli_mod.COMMAND_DWELL_S),
                ("factoryctl status --endpoint $ENDPOINT --token-file $TOKEN_FILE --name BAD", [ctl, "status", "--endpoint", fep, "--token-file", str(ftf), "--name", "BAD"], False, ["InvalidArgument"], cli_mod.COMMAND_DWELL_S),
                ("factoryctl result --endpoint $ENDPOINT --token-file $TOKEN_FILE --name items/job-1 --epoch 1 --artifact bad", [ctl, "result", "--endpoint", fep, "--token-file", str(ftf), "--name", "items/job-1", "--epoch", "1", "--artifact", "bad"], False, ["InvalidArgument"], cli_mod.COMMAND_DWELL_S),
                (f"factoryctl submit --endpoint $ENDPOINT --token-file $TOKEN_FILE {' '.join(sub_flags)}", [ctl, "submit", "--endpoint", fep, "--token-file", str(ftf), *sub_flags], True, ["OUTCOME_ADMITTED", "items/job-1"], cli_mod.SECTION_DWELL_S),
                ("factoryctl result --endpoint $ENDPOINT --token-file $TOKEN_FILE --name items/job-1 --epoch 9 --artifact manifest", [ctl, "result", "--endpoint", fep, "--token-file", str(ftf), "--name", "items/job-1", "--epoch", "9", "--artifact", "manifest"], False, ["NotFound"], cli_mod.FINAL_HOLD_S),
            ):
                t2 = cli_mod.record_command(fmt_events, t2, disp, argv, child_env, zero, need, dwell)
            fmt_events.append([round(t2, 6), "o", ""])
            cli_mod.assert_no_secrets(fmt_events, [fmt_secret])
            fmt_cast = output_dir / "gap-cli-formats-rejections.cast"
            cli_mod._write_cast_atomic(fmt_cast, {
                "version": 2, "width": cli_mod.COLS, "height": cli_mod.ROWS,
                "timestamp": int(time.time()), "duration": round(t2, 6),
                "title": "Software Factory CLI Job Formats & Validation Rejections",
                "timing_normalization": f"Virtual dwell {cli_mod.COMMAND_DWELL_S}s/{cli_mod.SECTION_DWELL_S}s/{cli_mod.FINAL_HOLD_S}s; PTY intact.",
            }, fmt_events)
            return [restart_cast, fmt_cast]
        finally:
            cli_mod.stop_process(proc)
            cli_mod.stop_process(proc2)
            cli_mod.stop_process(fmt_proc)


def git_revision_and_dirty_hash(repo_root: Path) -> Dict[str, str]:
    """Return exact git HEAD SHA and SHA-256 of `git diff HEAD`."""
    sha = subprocess.check_output(["git", "-C", str(repo_root), "rev-parse", "HEAD"], text=True).strip()
    diff_bytes = subprocess.check_output(["git", "-C", str(repo_root), "diff", "HEAD"])
    return {
        "commit": sha,
        "dirty_diff_sha256": hashlib.sha256(diff_bytes).hexdigest(),
        "dirty": "yes" if diff_bytes else "no",
    }


def transcode_to_mp4(mp4_encoder: str, src_video: Path, mp4_path: Path) -> None:
    """Convert an existing verified recording (.webm) into H.264 MP4 when an x264 encoder is provided."""
    subprocess.run(
        [
            mp4_encoder, "-v", "error", "-xerror", "-y",
            "-i", str(src_video),
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
            str(mp4_path),
        ],
        check=True,
    )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output_directory", type=Path)
    parser.add_argument("--decoder", default="")
    parser.add_argument("--media-tool", default="")
    parser.add_argument("--mp4-encoder", default="")
    parser.add_argument("--run-url", default="")
    args = parser.parse_args()

    casts = record_gap_cli_scenarios(args.output_directory)
    if args.decoder:
        verify_mod = _load_sibling("demo_verify", "verify.py")
        media = verify_mod._resolve_media_tool(args.media_tool)
        repo_root = Path(__file__).resolve().parents[2]
        rev = git_revision_and_dirty_hash(repo_root)
        names = [p.name for p in casts]
        for candidate in ("gap-cross-repo-stale-readiness.webm", "gap-board-reload-restart.webm"):
            if (args.output_directory / candidate).is_file():
                names.append(candidate)
        manifest = verify_mod.verify_directory(
            args.output_directory, args.decoder, media, names, rev["commit"], run_url=args.run_url,
        )
        mp4_enc = args.mp4_encoder
        for rec in manifest["recordings"]:
            rec["dirty_diff_sha256"] = rev["dirty_diff_sha256"]
            video_path = args.output_directory / rec["video_file"]
            if mp4_enc and video_path.is_file():
                mp4_path = video_path.with_suffix(".mp4")
                transcode_to_mp4(mp4_enc, video_path, mp4_path)
                rec["mp4_file"] = mp4_path.name
        manifest["dirty_diff_sha256"] = rev["dirty_diff_sha256"]
        (args.output_directory / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
