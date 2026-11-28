"""Record the real factoryctl CLI against isolated synthetic Core gRPC daemons."""
import argparse
import errno
import fcntl
import importlib.util
import json
import os
from pathlib import Path
import pty
import select
import socket
import struct
import subprocess
import sys
import tempfile
import termios
import time
from typing import Callable, Dict, List, Mapping, Optional, Sequence, Tuple

COLS = 100
ROWS = 30
DAEMON_READY_TIMEOUT_S = 10.0
JOB_SETTLE_TIMEOUT_S = 20.0
BANNER_DWELL_S = 1.2
PROMPT_BEAT_S = 0.6
COMMAND_DWELL_S = 2.6
SECTION_DWELL_S = 3.5
FINAL_HOLD_S = 3.8
ALLOWED_MODEL_KEY = "projects/example-factory/secrets/example-model-parent"
REJECTED_MODEL_KEY = "projects/factory-pilot/secrets/unlisted"
REPOSITORY = "example-partner/platform"

SYNTHETIC_LAUNCHER = """#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys, urllib.request

if sys.stdin.buffer.read(1) != b"\\x01":
    sys.exit(70)

def http_req(url, data=None):
    req = urllib.request.Request(url, data=data, method="PUT" if data is not None else "GET")
    with urllib.request.urlopen(req) as resp:
        return resp.read()

git_env = dict(os.environ, GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_NOSYSTEM="1")
creds = json.loads(http_req(os.environ["FACTORY_CREDENTIALS_URL"]))
pathlib.Path("source.bundle").write_bytes(http_req(creds["source_bundle_url"]))
subprocess.run(["git", "clone", "-q", "-b", "main", "source.bundle", "work"], check=True, env=git_env)
pathlib.Path("work/README.md").write_text("after\\n", encoding="utf-8")
patch = subprocess.check_output(["git", "-C", "work", "diff", "--", "README.md"], env=git_env)
if pathlib.Path("work/README.md").read_text(encoding="utf-8") != "after\\n":
    sys.exit(1)
print(f"synthetic-launcher: epoch={creds['epoch']} patch_bytes={len(patch)}", flush=True)
http_req(creds["log_upload_urls"]["patch.diff"], patch)
http_req(creds["log_upload_urls"]["test-result.json"], b'{"passed":true}\\n')
manifest = {
    "epoch": creds["epoch"],
    "outcome": "succeeded",
    "artifact": {"commit_sha": "c0ffee"},
    "gate_report": {"advisory": True, "passed": True, "commit_sha": "c0ffee", "results": [{"gate": "formatting", "passed": True}]},
}
http_req(creds["manifest_upload_url"], json.dumps(manifest).encode("utf-8"))
"""

SYNTHETIC_FAILING_LAUNCHER = """#!/usr/bin/env python3
import json, os, sys, urllib.request

if sys.stdin.buffer.read(1) != b"\\x01":
    sys.exit(70)

def http_req(url, data=None):
    req = urllib.request.Request(url, data=data, method="PUT" if data is not None else "GET")
    with urllib.request.urlopen(req) as resp:
        return resp.read()

creds = json.loads(http_req(os.environ["FACTORY_CREDENTIALS_URL"]))
print(f"synthetic-launcher: epoch={creds['epoch']} declared formatting check failed", flush=True)
http_req(creds["log_upload_urls"]["test-result.json"], b'{"passed":false,"failed":"go-format"}\\n')
manifest = {
    "epoch": creds["epoch"],
    "outcome": "semantic_failure",
    "reason": "declared formatting check failed",
    "gate_report": {"advisory": True, "passed": False, "results": [{"gate": "formatting", "passed": False}]},
}
http_req(creds["manifest_upload_url"], json.dumps(manifest).encode("utf-8"))
"""


def _load_validate_cast() -> Callable[[Path], None]:
    verify_path = Path(__file__).resolve().with_name("verify.py")
    spec = importlib.util.spec_from_file_location("demo_verify", verify_path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {verify_path}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module.validate_cast


def _require_executable(path: Path, label: str) -> Path:
    if not path.is_file() or not os.access(path, os.X_OK):
        raise FileNotFoundError(f"{label} binary not executable: {path}")
    return path


def resolve_paths(env: Mapping[str, str], repo_root: Path) -> Tuple[Path, Path, Path, Optional[Path]]:
    """Resolve factoryctl, e2etestdaemon, profile, and optional test launcher."""
    factoryctl = _require_executable(
        Path(env.get("FACTORYCTL") or repo_root / "bazel-bin/cmd/factoryctl/factoryctl_/factoryctl"),
        "FACTORYCTL",
    )
    daemon = _require_executable(
        Path(env.get("FACTORY_CORE_DAEMON") or repo_root / "bazel-bin/core/e2etestdaemon/e2etestdaemon_/e2etestdaemon"),
        "FACTORY_CORE_DAEMON",
    )
    profile = Path(env.get("FACTORY_PROFILE") or repo_root / "infra/profiles/standard-v1.json")
    if not profile.is_file():
        raise FileNotFoundError(f"Profile JSON not found: {profile}")
    # Ignore CI's production FACTORY_LAUNCHER (cmd/launcher), which enforces live allowlists and prek;
    # e2etestdaemon pairs with the isolated synthetic launcher or explicit FACTORY_TEST_LAUNCHER.
    test_launcher_val = env.get("FACTORY_TEST_LAUNCHER")
    test_launcher = _require_executable(Path(test_launcher_val), "FACTORY_TEST_LAUNCHER") if test_launcher_val else None
    return factoryctl, daemon, profile, test_launcher


def clean_child_env(env: Mapping[str, str], work_dir: Path) -> Dict[str, str]:
    """Return a clean environment free of cloud, GitHub, and model credentials."""
    blocked = ("GH_", "GITHUB_", "ACTIONS_", "GOOGLE_", "OPENROUTER_")
    cleaned = {k: v for k, v in env.items() if k != "BUILDBUDDY_API_KEY" and not k.startswith(blocked)}
    cleaned.update({
        "HOME": str(work_dir),
        "TMPDIR": str(work_dir),
        "GIT_CONFIG_GLOBAL": "/dev/null",
        "GIT_CONFIG_NOSYSTEM": "1",
        "TERM": "xterm-256color",
    })
    return cleaned


def _run_git(cwd: Path, args: Sequence[str], env: Mapping[str, str]) -> str:
    res = subprocess.run(["git", *args], cwd=str(cwd), env=env, capture_output=True, text=True, check=False)
    if res.returncode != 0:
        raise RuntimeError(f"git {' '.join(args)} failed: {res.stderr}")
    return res.stdout


def create_synthetic_bundle(work_dir: Path) -> Tuple[Path, str]:
    """Build a deterministic single-commit repository bundle on branch main."""
    git_env = clean_child_env(os.environ, work_dir)
    repo_dir = work_dir / "repo"
    repo_dir.mkdir(mode=0o700, exist_ok=True)
    _run_git(repo_dir, ["init", "-q", "-b", "main"], git_env)
    _run_git(repo_dir, ["config", "user.name", "Fixture"], git_env)
    _run_git(repo_dir, ["config", "user.email", "fixture@example.invalid"], git_env)
    (repo_dir / "README.md").write_text("before\n", encoding="utf-8")
    _run_git(repo_dir, ["add", "README.md"], git_env)
    _run_git(repo_dir, ["commit", "-q", "-m", "fixture base"], git_env)
    base_sha = _run_git(repo_dir, ["rev-parse", "HEAD"], git_env).strip()
    bare_dir = work_dir / "bare.git"
    _run_git(work_dir, ["clone", "-q", "--bare", str(repo_dir), str(bare_dir)], git_env)
    bundle_path = work_dir / "source.bundle"
    _run_git(bare_dir, ["bundle", "create", str(bundle_path), "--all"], git_env)
    return bundle_path, base_sha


def write_synthetic_launcher(work_dir: Path, script: str = SYNTHETIC_LAUNCHER, subdir: str = "") -> Path:
    """Create an executable synthetic launcher script named 'launcher'."""
    target_dir = work_dir / subdir if subdir else work_dir
    target_dir.mkdir(parents=True, exist_ok=True)
    launcher_path = target_dir / "launcher"
    launcher_path.write_text(script, encoding="utf-8")
    launcher_path.chmod(0o700)
    return launcher_path


def _close_pipes(proc: subprocess.Popen) -> None:
    for stream in (proc.stdout, proc.stderr):
        if stream is not None:
            stream.close()


def stop_process(proc: Optional[subprocess.Popen]) -> None:
    """Terminate a background daemon process cleanly."""
    if proc is None:
        return
    try:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
    finally:
        _close_pipes(proc)


def start_daemon(
    daemon_bin: Path, state_dir: Path, launcher: Path, bundle: Path, base_sha: str, profile: Path, env: Mapping[str, str],
) -> Tuple[subprocess.Popen, str, Path]:
    """Start an isolated e2etestdaemon instance and wait for gRPC + core.token."""
    state_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(state_dir, 0o700)
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        port = int(sock.getsockname()[1])
    endpoint = f"127.0.0.1:{port}"
    proc = subprocess.Popen(
        [str(daemon_bin), "--state-dir", str(state_dir), "--listen", endpoint, "--launcher", str(launcher), "--bundle", str(bundle), "--base", base_sha, "--profile", str(profile)],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
    )
    token_file = state_dir / "core.token"
    deadline = time.monotonic() + DAEMON_READY_TIMEOUT_S
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            _, err_bytes = proc.communicate(timeout=2)
            raise RuntimeError(f"e2etestdaemon exited early ({proc.returncode}): {err_bytes.decode('utf-8', 'replace')}")
        if token_file.is_file() and len(token_file.read_text(encoding="utf-8").strip()) == 64:
            try:
                with socket.create_connection(("127.0.0.1", port), timeout=0.1):
                    return proc, endpoint, token_file
            except OSError:
                pass
        time.sleep(0.05)
    stop_process(proc)
    raise RuntimeError("Timed out waiting for e2etestdaemon readiness")


def _drain_pty(master_fd: int, proc: subprocess.Popen) -> List[Tuple[float, bytes]]:
    chunks = []
    while True:
        ready, _, _ = select.select([master_fd], [], [], 0.05)
        if ready:
            try:
                data = os.read(master_fd, 4096)
            except OSError as exc:
                if exc.errno == errno.EIO:
                    break
                raise
            if not data:
                break
            chunks.append((time.monotonic(), data))
        elif proc.poll() is not None:
            tail, _, _ = select.select([master_fd], [], [], 0.02)
            if not tail:
                break
    return chunks


def record_command(
    events: List[list],
    clock_t: float,
    display_cmd: str,
    argv: Sequence[str],
    env: Mapping[str, str],
    expect_zero: bool,
    required_substrings: Sequence[str],
    dwell_after: float = COMMAND_DWELL_S,
) -> float:
    """Execute argv on a real PTY, preserve output verbatim, and advance virtual dwell."""
    prompt_t = round(clock_t, 6)
    events.append([prompt_t, "o", f"\r\n$ {display_cmd}\r\n"])

    master_fd, slave_fd = pty.openpty()
    fcntl.ioctl(slave_fd, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))
    cmd_started = time.monotonic()
    try:
        proc = subprocess.Popen(list(argv), stdin=slave_fd, stdout=slave_fd, stderr=slave_fd, close_fds=True, start_new_session=True, env=env)
        os.close(slave_fd)
        slave_fd = -1
        raw_chunks = _drain_pty(master_fd, proc)
        rc = proc.wait(timeout=10)
    finally:
        if slave_fd >= 0:
            os.close(slave_fd)
        os.close(master_fd)

    out_base = prompt_t + PROMPT_BEAT_S
    last_t = prompt_t
    collected = []
    for chunk_ts, chunk_bytes in raw_chunks:
        text = chunk_bytes.decode("utf-8", "replace")
        last_t = max(round(out_base + max(0.0, chunk_ts - cmd_started), 6), round(last_t + 0.001, 6))
        events.append([last_t, "o", text])
        collected.append(text)

    combined = "".join(collected)
    if expect_zero != (rc == 0):
        want = "0" if expect_zero else "non-zero"
        raise RuntimeError(f"Expected {want} exit for `{display_cmd}`, got {rc}:\n{combined}")
    for expected in required_substrings:
        if expected not in combined:
            raise RuntimeError(f"Output for `{display_cmd}` missing {expected!r}:\n{combined}")

    exit_t = max(round(out_base + 0.05, 6), round(last_t + 0.05, 6))
    events.append([exit_t, "o", f"[exit {rc}]\r\n"])
    return round(exit_t + dwell_after, 6)


def _wait_for_job_outcome(
    factoryctl: Path, endpoint: str, token_file: Path, env: Mapping[str, str], target_tokens: Sequence[str], unexpected_tokens: Sequence[str] = (),
) -> None:
    deadline = time.monotonic() + JOB_SETTLE_TIMEOUT_S
    last_out = ""
    while time.monotonic() < deadline:
        res = subprocess.run([str(factoryctl), "status", "--endpoint", endpoint, "--token-file", str(token_file), "--name", "items/job-1"], env=env, capture_output=True, text=True, check=False)
        last_out = res.stdout + res.stderr
        if res.returncode == 0 and any(tok in res.stdout for tok in target_tokens):
            return
        if any(bad in last_out for bad in unexpected_tokens):
            raise RuntimeError(f"Synthetic attempt settled unexpectedly:\n{last_out}")
        time.sleep(0.1)
    raise RuntimeError(f"Timed out waiting for synthetic item settlement ({target_tokens}):\n{last_out}")


def assert_no_secrets(events: Sequence[list], secrets: Sequence[str]) -> None:
    """Fail closed if any secret token string appears in recorded terminal events."""
    active = [s for s in secrets if s]
    for event in events:
        if any(secret in event[2] for secret in active):
            raise RuntimeError("Sensitive token value leaked into terminal recording")


def _write_cast_atomic(output_path: Path, header: Mapping[str, object], events: Sequence[list]) -> None:
    output_path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=".cli.cast.", dir=str(output_path.parent))
    tmp_path = Path(tmp_name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            stream.write(json.dumps(header) + "\n")
            for event in events:
                stream.write(json.dumps(event) + "\n")
        _load_validate_cast()(tmp_path)
        os.replace(tmp_path, output_path)
    except Exception:
        if tmp_path.exists():
            tmp_path.unlink()
        raise


def _submit_step(
    ctl: str, ep: str, tf: str, ep_label: str, tf_label: str,
    key: str, issue: str, model_key: str, expect_zero: bool, need: Sequence[str], dwell: float = COMMAND_DWELL_S,
) -> dict:
    flags = ["--key", key, "--repository", REPOSITORY, "--issue", issue, "--label", "factory", "--model-key", model_key, "--requester", "fixture:demo"]
    return {
        "display": f"factoryctl submit --endpoint {ep_label} --token-file {tf_label} {' '.join(flags)}",
        "argv": [ctl, "submit", "--endpoint", ep, "--token-file", tf, *flags],
        "expect_zero": expect_zero,
        "need": list(need),
        "dwell": dwell,
    }


def _scenario_chapters(
    factoryctl: Path, endpoint: str, token_file: Path, bad_token_file: Path,
    fail_endpoint: str, fail_token_file: Path, reject_endpoint: str, reject_token_file: Path,
    recover_endpoint: str, recover_token_file: Path,
) -> List[dict]:
    ctl, ep, tf, btf = str(factoryctl), endpoint, str(token_file), str(bad_token_file)
    fep, ftf = fail_endpoint, str(fail_token_file)
    rep, rtf = reject_endpoint, str(reject_token_file)
    kep, ktf = recover_endpoint, str(recover_token_file)
    return [
        {
            "id": "chapter-cli-guardrails",
            "title": "Chapter 1: Goal & fail-closed Core gRPC guardrails",
            "badge": "CLI / SECURITY",
            "role_handoff": "Operator -> Core gRPC FactoryService",
            "caption": "factoryctl rejects missing/bad tokens and non-loopback targets before touching Core.",
            "features": ["002-Local-Pilot-Auth", "001-US2"],
            "phase": "before_settle",
            "steps": [
                {"display": "factoryctl status --endpoint $ENDPOINT --name items/job-1", "argv": [ctl, "status", "--endpoint", ep, "--name", "items/job-1"], "expect_zero": False, "need": ["Unauthenticated"], "dwell": COMMAND_DWELL_S},
                {"display": "factoryctl status --endpoint $ENDPOINT --token-file $BAD_TOKEN_FILE --name items/job-1", "argv": [ctl, "status", "--endpoint", ep, "--token-file", btf, "--name", "items/job-1"], "expect_zero": False, "need": ["Unauthenticated"], "dwell": COMMAND_DWELL_S},
                {"display": "factoryctl status --endpoint 192.0.2.1:8080 --token-file $TOKEN_FILE --name items/job-1", "argv": [ctl, "status", "--endpoint", "192.0.2.1:8080", "--token-file", tf, "--name", "items/job-1"], "expect_zero": False, "need": ["loopback"], "dwell": SECTION_DWELL_S},
            ],
        },
        {
            "id": "chapter-cli-admission",
            "title": "Chapter 2: Admit issue #42 with idempotency & key-conflict guard",
            "badge": "CLI / INTAKE",
            "role_handoff": "Operator -> Intake -> Core Controller",
            "caption": "Missing item fails NotFound; submit admits issue #42, replays idempotently, and blocks conflicts.",
            "features": ["002-Local-Pilot-Admit", "002-US3"],
            "phase": "before_settle",
            "steps": [
                {"display": "factoryctl status --endpoint $ENDPOINT --token-file $TOKEN_FILE --name items/missing", "argv": [ctl, "status", "--endpoint", ep, "--token-file", tf, "--name", "items/missing"], "expect_zero": False, "need": ["NotFound"], "dwell": COMMAND_DWELL_S},
                _submit_step(ctl, ep, tf, "$ENDPOINT", "$TOKEN_FILE", "demo-key-1", "42", ALLOWED_MODEL_KEY, True, ["OUTCOME_ADMITTED", "items/job-1"]),
                _submit_step(ctl, ep, tf, "$ENDPOINT", "$TOKEN_FILE", "demo-key-1", "42", ALLOWED_MODEL_KEY, True, ["items/job-1"]),
                _submit_step(ctl, ep, tf, "$ENDPOINT", "$TOKEN_FILE", "demo-key-1", "43", ALLOWED_MODEL_KEY, False, ["AlreadyExists"], SECTION_DWELL_S),
            ],
        },
        {
            "id": "chapter-cli-artifacts",
            "title": "Chapter 3: Poll SUCCEEDED outcome & inspect evidence artifacts",
            "badge": "CLI / EVIDENCE",
            "role_handoff": "Worker -> Core Stores -> Operator",
            "caption": "Polls settled status and inspects patch, test-result, manifest, and launcher-log artifacts.",
            "features": ["002-Local-Pilot-Result", "002-US1", "002-US5"],
            "phase": "after_settle",
            "steps": [
                {"display": "factoryctl status --endpoint $ENDPOINT --token-file $TOKEN_FILE --name items/job-1", "argv": [ctl, "status", "--endpoint", ep, "--token-file", tf, "--name", "items/job-1"], "expect_zero": True, "need": ["items/job-1", "OUTCOME_SUCCEEDED"], "dwell": COMMAND_DWELL_S},
                *[
                    {
                        "display": f"factoryctl result --endpoint $ENDPOINT --token-file $TOKEN_FILE --name items/job-1 --epoch 1 --artifact {artifact}",
                        "argv": [ctl, "result", "--endpoint", ep, "--token-file", tf, "--name", "items/job-1", "--epoch", "1", "--artifact", artifact],
                        "expect_zero": expect_zero, "need": need, "dwell": dwell,
                    }
                    for artifact, expect_zero, need, dwell in (
                        ("patch", True, ["content"], COMMAND_DWELL_S),
                        ("test-result", True, ["content"], COMMAND_DWELL_S),
                        ("manifest", True, ["content"], COMMAND_DWELL_S),
                        ("launcher-log", True, ["content"], COMMAND_DWELL_S),
                        ("worker-log", False, ["NotFound"], SECTION_DWELL_S),
                    )
                ],
            ],
        },
        {
            "id": "chapter-cli-failure-recovery",
            "title": "Chapter 4: Worker failure diagnostics, policy refusal & recovery",
            "badge": "CLI / RECOVERY",
            "role_handoff": "Failing Worker -> Operator Diagnostics -> Recovery Admit",
            "caption": "Inspects semantic failure & test logs, blocks unlisted model key, and recovers with allowed key.",
            "features": ["002-Local-Pilot-Failure", "002-US3", "002-US4"],
            "phase": "failure_recovery",
            "steps": [
                _submit_step(ctl, fep, ftf, "$FAIL_ENDPOINT", "$FAIL_TOKEN_FILE", "demo-fail-1", "42", ALLOWED_MODEL_KEY, True, ["OUTCOME_ADMITTED", "items/job-1"]),
                {"settle_fail": True, "display": "factoryctl status --endpoint $FAIL_ENDPOINT --token-file $FAIL_TOKEN_FILE --name items/job-1", "argv": [ctl, "status", "--endpoint", fep, "--token-file", ftf, "--name", "items/job-1"], "expect_zero": True, "need": ["OUTCOME_SEMANTIC_FAILURE", "STATE_PARKED"], "dwell": COMMAND_DWELL_S},
                {"display": "factoryctl result --endpoint $FAIL_ENDPOINT --token-file $FAIL_TOKEN_FILE --name items/job-1 --epoch 1 --artifact test-result", "argv": [ctl, "result", "--endpoint", fep, "--token-file", ftf, "--name", "items/job-1", "--epoch", "1", "--artifact", "test-result"], "expect_zero": True, "need": ["content"], "dwell": COMMAND_DWELL_S},
                _submit_step(ctl, rep, rtf, "$REJECT_ENDPOINT", "$REJECT_TOKEN_FILE", "demo-reject-1", "42", REJECTED_MODEL_KEY, True, ["OUTCOME_REJECTED", "REJECTION_REASON_MODEL_KEY_NOT_ALLOWED"]),
                _submit_step(ctl, kep, ktf, "$RECOVER_ENDPOINT", "$RECOVER_TOKEN_FILE", "demo-recover-1", "42", ALLOWED_MODEL_KEY, True, ["OUTCOME_ADMITTED", "items/job-1"], FINAL_HOLD_S),
            ],
        },
    ]


def run_recording(output_dir: Path, env: Optional[Mapping[str, str]] = None, repo_root: Optional[Path] = None) -> Path:
    """Run factoryctl chapters against isolated synthetic Core daemons and write cli.cast."""
    base_env = os.environ if env is None else env
    factoryctl, daemon_bin, profile, test_launcher = resolve_paths(base_env, repo_root or Path(__file__).resolve().parents[2])

    with tempfile.TemporaryDirectory(prefix="factory-cli-demo-") as tmp_str:
        work_dir = Path(tmp_str)
        os.chmod(work_dir, 0o700)
        child_env = clean_child_env(base_env, work_dir)
        bundle, base_sha = create_synthetic_bundle(work_dir)
        launcher = test_launcher or write_synthetic_launcher(work_dir)
        fail_launcher = test_launcher or write_synthetic_launcher(work_dir, SYNTHETIC_FAILING_LAUNCHER, subdir="fail-bin")
        bad_token_file = work_dir / "wrong.token"
        bad_token_file.write_text("0" * 64 + "\n", encoding="utf-8")
        bad_token_file.chmod(0o600)

        primary_proc = fail_proc = reject_proc = recover_proc = None
        try:
            primary_proc, endpoint, token_file = start_daemon(daemon_bin, work_dir / "state-primary", launcher, bundle, base_sha, profile, child_env)
            fail_proc, fail_endpoint, fail_token_file = start_daemon(daemon_bin, work_dir / "state-fail", fail_launcher, bundle, base_sha, profile, child_env)
            reject_proc, reject_endpoint, reject_token_file = start_daemon(daemon_bin, work_dir / "state-reject", launcher, bundle, base_sha, profile, child_env)
            recover_proc, recover_endpoint, recover_token_file = start_daemon(daemon_bin, work_dir / "state-recover", launcher, bundle, base_sha, profile, child_env)
            secrets = [
                token_file.read_text(encoding="utf-8").strip(),
                fail_token_file.read_text(encoding="utf-8").strip(),
                reject_token_file.read_text(encoding="utf-8").strip(),
                recover_token_file.read_text(encoding="utf-8").strip(),
            ]
            chapters = _scenario_chapters(
                factoryctl, endpoint, token_file, bad_token_file,
                fail_endpoint, fail_token_file, reject_endpoint, reject_token_file,
                recover_endpoint, recover_token_file,
            )

            events: List[list] = [[0.01, "o", "# Software Factory CLI Walkthrough (native Core gRPC + isolated synthetic daemons)\r\n"]]
            clock_t = round(0.01 + BANNER_DWELL_S, 6)
            chapter_meta = []
            settled_primary = False
            for chapter in chapters:
                if chapter["phase"] == "after_settle" and not settled_primary:
                    _wait_for_job_outcome(factoryctl, endpoint, token_file, child_env, ("OUTCOME_SUCCEEDED",), ("OUTCOME_INFRA_FAILURE", "OUTCOME_SEMANTIC_FAILURE"))
                    settled_primary = True
                start_s = round(clock_t, 6)
                events.append([start_s, "o", f"\r\n# --- {chapter['title']} ---\r\n"])
                clock_t = round(start_s + 0.4, 6)
                for step in chapter["steps"]:
                    if step.get("settle_fail"):
                        _wait_for_job_outcome(factoryctl, fail_endpoint, fail_token_file, child_env, ("OUTCOME_SEMANTIC_FAILURE",), ("OUTCOME_SUCCEEDED", "OUTCOME_INFRA_FAILURE"))
                    clock_t = record_command(events, clock_t, step["display"], step["argv"], child_env, step["expect_zero"], step["need"], step["dwell"])
                chapter_meta.append({
                    "id": chapter["id"], "title": chapter["title"], "badge": chapter["badge"],
                    "role_handoff": chapter["role_handoff"], "caption": chapter["caption"],
                    "features": chapter["features"], "start_sec": start_s, "end_sec": round(clock_t, 6),
                })
            final_t = round(clock_t, 6)
            events.append([final_t, "o", ""])

            assert_no_secrets(events, secrets)
            header = {
                "version": 2, "width": COLS, "height": ROWS, "timestamp": int(time.time()), "duration": final_t,
                "title": "Software Factory factoryctl native Core gRPC walkthrough (normalized replay timing)",
                "timing_normalization": f"Virtual dwell added without runtime sleep: {COMMAND_DWELL_S}s between commands, {SECTION_DWELL_S}s between sections, {FINAL_HOLD_S}s final hold; PTY output intact.",
            }
            cast_path = Path(output_dir) / "cli.cast"
            _write_cast_atomic(cast_path, header, events)
            (Path(output_dir) / "cli-chapters.json").write_text(json.dumps({"chapters": chapter_meta}, indent=2) + "\n", encoding="utf-8")
            return cast_path
        finally:
            stop_process(primary_proc)
            stop_process(fail_proc)
            stop_process(reject_proc)
            stop_process(recover_proc)


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output_directory", type=Path)
    run_recording(parser.parse_args(argv).output_directory)
    return 0


if __name__ == "__main__":
    sys.exit(main())
