"""Verify clean-checkout, zero-config public fixture and instrumented fake owner."""
import argparse
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Any

BLOCKED_PREFIXES = (
    "GH_",
    "GITHUB_",
    "ACTIONS_",
    "GOOGLE_",
    "OPENROUTER_",
    "FACTORY_",
    "CLOUDSDK_",
)
READY_TIMEOUT_S = 15.0
HTTP_OK = 200
HTTP_UNAUTHORIZED = 401
BOARD_COLUMN_COUNT = 4


def clean_fixture_env(env: Mapping[str, str], home_dir: Path) -> dict[str, str]:
    """Return a clean environment free of private account or organization secrets."""
    cleaned = {
        k: v
        for k, v in env.items()
        if k != "BUILDBUDDY_API_KEY" and not k.startswith(BLOCKED_PREFIXES)
    }
    cleaned["HOME"] = str(home_dir)
    cleaned["TMPDIR"] = str(home_dir)
    return cleaned


def _stop_process(proc: subprocess.Popen | None) -> None:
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
        for stream in (proc.stdout, proc.stderr):
            if stream is not None:
                stream.close()


def _read_readiness(
    proc: subprocess.Popen, timeout_s: float = READY_TIMEOUT_S
) -> dict[str, str]:
    lines: list[str] = []
    err_box: list[BaseException] = []

    def reader() -> None:
        try:
            assert proc.stdout is not None
            line = proc.stdout.readline()
            if line:
                lines.append(line.decode("utf-8", "replace"))
        except BaseException as exc:  # pragma: no cover - defensive pipe read guard
            err_box.append(exc)

    thread = threading.Thread(target=reader, daemon=True)
    thread.start()
    thread.join(timeout=timeout_s)
    if err_box:
        raise RuntimeError(f"Failed reading fixture readiness: {err_box[0]}")
    if not lines:
        stderr_text = ""
        if proc.poll() is not None and proc.stderr is not None:
            stderr_text = proc.stderr.read().decode("utf-8", "replace")
        raise RuntimeError(
            f"Fixture failed to emit readiness within {timeout_s}s: {stderr_text}"
        )
    payload = json.loads(lines[0])
    origin = payload.get("origin", "")
    cred = payload.get("token", "")
    parsed = urllib.parse.urlparse(origin)
    if parsed.scheme != "http" or parsed.hostname != "127.0.0.1" or not cred:
        raise RuntimeError(f"Invalid fixture readiness payload: {origin!r}")
    return {"origin": origin, "token": cred}


def _http_get_text(url: str) -> tuple[int, str]:
    req = urllib.request.Request(url, method="GET")
    with urllib.request.urlopen(req, timeout=5) as resp:
        return resp.status, resp.read().decode("utf-8", "replace")


def _post_inspect_board(
    origin: str, auth_header: str = ""
) -> tuple[int, dict[str, Any], str]:
    headers = {"Content-Type": "application/json"}
    if auth_header:
        headers["Authorization"] = auth_header
    req = urllib.request.Request(
        f"{origin}/selamy.factory.v1.BoardService/InspectBoard",
        data=b"{}",
        headers=headers,
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            body = json.loads(resp.read().decode("utf-8"))
            req_id = resp.headers.get("X-Request-Id", "")
            return resp.status, body, req_id
    except urllib.error.HTTPError as exc:
        req_id = exc.headers.get("X-Request-Id", "") if exc.headers else ""
        return exc.code, {}, req_id


def _run_fixture_probe(
    fixture_bin: Path,
    extra_args: Sequence[str],
    env: Mapping[str, str],
) -> dict[str, Any]:
    proc = subprocess.Popen(
        [str(fixture_bin), *extra_args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=dict(env),
    )
    try:
        ready = _read_readiness(proc)
        origin = ready["origin"]
        cred = ready["token"]
        index_status, index_html = _http_get_text(f"{origin}/")
        if (
            index_status != HTTP_OK
            or "Factory operating board" not in index_html
            or "main.js" not in index_html
        ):
            raise RuntimeError(f"Unexpected index response status={index_status}")
        js_status, js_body = _http_get_text(f"{origin}/main.js")
        if js_status != HTTP_OK or not js_body:
            raise RuntimeError(f"Unexpected main.js response status={js_status}")
        unauth_status, _, _ = _post_inspect_board(origin)
        if unauth_status != HTTP_UNAUTHORIZED:
            raise RuntimeError(
                f"Expected 401 for unauthenticated InspectBoard, got {unauth_status}"
            )
        auth_status, payload, req_id = _post_inspect_board(origin, f"Bearer {cred}")
        if auth_status != HTTP_OK or not req_id:
            raise RuntimeError(
                f"Expected 200 and X-Request-Id, got status={auth_status} "
                f"req_id={req_id!r}"
            )
        view = payload.get("view", {})
        columns = [col.get("title", "") for col in view.get("columns", [])]
        if view.get("mode") != "PAUSED" or len(columns) != BOARD_COLUMN_COUNT:
            raise RuntimeError(f"Unexpected BoardView payload: {payload}")
        return {
            "origin": origin,
            "index_status": index_status,
            "unauth_status": unauth_status,
            "auth_status": auth_status,
            "request_id": req_id,
            "mode": view.get("mode"),
            "columns": columns,
            "sources": [src.get("repository", "") for src in view.get("sources", [])],
        }
    finally:
        _stop_process(proc)


def verify_missing_config_guidance(
    factoryboard_bin: Path, env: Mapping[str, str]
) -> dict[str, Any]:
    """Run factoryboard with omitted --config and assert actionable guidance."""
    res = subprocess.run(
        [str(factoryboard_bin)],
        env=dict(env),
        capture_output=True,
        text=True,
        timeout=15,
        check=False,
    )
    if res.returncode == 0:
        raise RuntimeError(
            "Expected non-zero exit when factoryboard --config is omitted"
        )
    stderr = res.stderr.strip()
    if "--config" not in stderr or "README.md" not in stderr:
        raise RuntimeError(
            f"Expected actionable --config and README.md guidance, got: {stderr!r}"
        )
    for banned in ("testfixture", "e2e_test", "hosted_story_test"):
        if banned in stderr:
            raise RuntimeError(
                f"Unexpected non-operator term {banned!r} in factoryboard stderr: "
                f"{stderr!r}"
            )
    return {"exit_code": res.returncode, "stderr": stderr}


def run_public_fixture_verification(
    fixture_bin: Path,
    revision: str,
    run_url: str = "",
    revision_url: str = "",
    factoryboard_bin: Path | None = None,
    **options: Any,
) -> dict[str, Any]:
    """Run zero-flag public fixture and instrumented owner checks without secrets."""
    env: Mapping[str, str] | None = options.pop("env", None)
    if options:
        unexpected = ", ".join(sorted(options))
        raise TypeError(f"Unexpected keyword argument(s): {unexpected}")
    base_env = os.environ if env is None else env
    with tempfile.TemporaryDirectory(prefix="public-fixture-check-") as tmp_str:
        work_dir = Path(tmp_str)
        work_dir.chmod(0o700)
        child_env = clean_fixture_env(base_env, work_dir)
        has_blocked = any(
            k == "BUILDBUDDY_API_KEY" or k.startswith(BLOCKED_PREFIXES)
            for k in child_env
        )
        if has_blocked:
            raise RuntimeError(
                "Credential environment variable leaked into fixture environment"
            )

        default_run = _run_fixture_probe(fixture_bin, [], child_env)
        receipt_path = work_dir / "wire-receipts.jsonl"
        owner_run = _run_fixture_probe(
            fixture_bin, ["--receipt-log", str(receipt_path)], child_env
        )
        raw_lines = [
            line.strip()
            for line in receipt_path.read_text(encoding="utf-8").splitlines()
            if line.strip()
        ]
        if len(raw_lines) != 1:
            raise RuntimeError(
                f"Expected exactly 1 owner gRPC receipt, found {len(raw_lines)}: "
                f"{raw_lines}"
            )
        receipt = json.loads(raw_lines[0])
        if (
            receipt.get("request_id") != owner_run["request_id"]
            or receipt.get("outcome") != "accepted"
            or receipt.get("grpc_code") != "OK"
        ):
            raise RuntimeError(
                f"Instrumented gRPC owner receipt mismatch: {receipt} vs {owner_run}"
            )
        owner_run["wire_receipt"] = {
            "seq": receipt.get("seq"),
            "request_id": receipt.get("request_id"),
            "outcome": receipt.get("outcome"),
            "grpc_code": receipt.get("grpc_code"),
            "mode": receipt.get("mode"),
            "columns": receipt.get("columns"),
        }

        commit_url = revision_url
        if not commit_url and run_url and "/actions/runs/" in run_url and revision:
            base = run_url.split("/actions/runs/", 1)[0].rstrip("/")
            commit_url = f"{base}/commit/{revision}"

        result: dict[str, Any] = {
            "commit": revision,
            "commit_url": commit_url,
            "run_url": run_url,
            "credentials_present": False,
            "verified_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "default_run": default_run,
            "instrumented_owner_run": owner_run,
        }
        if factoryboard_bin is not None:
            result["missing_config_check"] = verify_missing_config_guidance(
                factoryboard_bin, child_env
            )
        return result


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--fixture-bin", type=Path, required=True)
    parser.add_argument("--factoryboard-bin", type=Path, default=None)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--revision", default="")
    parser.add_argument("--revision-url", default="")
    parser.add_argument("--run-url", default="")
    args = parser.parse_args(argv)
    sha = (
        args.revision
        or subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    )
    result = run_public_fixture_verification(
        args.fixture_bin,
        sha,
        run_url=args.run_url,
        revision_url=args.revision_url,
        factoryboard_bin=args.factoryboard_bin,
    )
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
