"""Unit tests for clean zero-flag public fixture and instrumented owner verification."""

import importlib.util
import json
import os
import shutil
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent


def load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


pub_mod = load_module("public_fixture", HERE / "public_fixture.py")


def find_binary(env_var: str, default_rel: str) -> Path:
    raw = os.environ.get(env_var, "")
    candidates = []
    if raw:
        candidates.append(Path(raw))
        runfiles_dir = (
            os.environ.get("RUNFILES_DIR", "") or os.environ.get("TEST_SRCDIR", "")
        )
        workspace = os.environ.get("TEST_WORKSPACE", "_main")
        if runfiles_dir:
            candidates.append(Path(runfiles_dir) / workspace / raw)
    candidates.append(Path(default_rel))
    for path in candidates:
        if path.is_file():
            return path.resolve()
    raise FileNotFoundError(
        f"Unable to locate binary via {env_var}={raw!r} or {default_rel}"
    )


class PublicFixtureVerificationTests(unittest.TestCase):
    def setUp(self):
        self.fixture_bin = find_binary(
            "TESTFIXTURE_BIN",
            "bff/testfixture/testfixture_/testfixture",
        )
        self.board_bin = find_binary(
            "FACTORYBOARD_BIN",
            "cmd/factoryboard/factoryboard_/factoryboard",
        )

    def test_clean_fixture_env_strips_blocked_prefixes_and_buildbuddy_key(self):
        with tempfile.TemporaryDirectory(prefix="pub-fixture-env-") as tmp_dir:
            home_dir = Path(tmp_dir)
            poisoned = {
                "PATH": "/usr/bin:/bin",
                "GH_TOKEN": "gh-secret",
                "GITHUB_TOKEN": "github-secret",
                "ACTIONS_RUNTIME_TOKEN": "actions-secret",
                "GOOGLE_APPLICATION_CREDENTIALS": "/tmp/adc.json",
                "OPENROUTER_API_KEY": "openrouter-secret",
                "FACTORY_TARGET_ALLOWLIST_PATH": "/tmp/allowlist.json",
                "CLOUDSDK_AUTH_ACCESS_TOKEN": "cloudsdk-secret",
                "BUILDBUDDY_API_KEY": "buildbuddy-secret",
            }
            cleaned = pub_mod.clean_fixture_env(poisoned, home_dir)
            assert cleaned["PATH"] == "/usr/bin:/bin"
            assert cleaned["HOME"] == str(home_dir)
            assert cleaned["TMPDIR"] == str(home_dir)
            for blocked in (
                "GH_TOKEN",
                "GITHUB_TOKEN",
                "ACTIONS_RUNTIME_TOKEN",
                "GOOGLE_APPLICATION_CREDENTIALS",
                "OPENROUTER_API_KEY",
                "FACTORY_TARGET_ALLOWLIST_PATH",
                "CLOUDSDK_AUTH_ACCESS_TOKEN",
                "BUILDBUDDY_API_KEY",
            ):
                assert blocked not in cleaned

    def test_verifies_real_zero_flag_fixture_and_config_guidance(self):
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "GH_TOKEN": "should-be-stripped",
            "GITHUB_TOKEN": "should-be-stripped",
            "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "should-be-stripped",
            "GOOGLE_CLOUD_PROJECT": "should-be-stripped",
            "OPENROUTER_API_KEY": "should-be-stripped",
            "FACTORY_SECRET_KEY": "should-be-stripped",
            "CLOUDSDK_CORE_ACCOUNT": "should-be-stripped",
            "BUILDBUDDY_API_KEY": "should-be-stripped",
        }
        run_url = (
            "https://github.com/selamy-labs/software-factory-engine/actions/runs/42"
        )
        result = pub_mod.run_public_fixture_verification(
            self.fixture_bin,
            "abc1234",
            run_url=run_url,
            factoryboard_bin=self.board_bin,
            env=env,
        )
        assert not result["credentials_present"]
        assert (
            result["commit_url"]
            == "https://github.com/selamy-labs/software-factory-engine/commit/abc1234"
        )
        assert result["default_run"]["index_status"] == pub_mod.HTTP_OK
        assert result["default_run"]["unauth_status"] == pub_mod.HTTP_UNAUTHORIZED
        assert result["default_run"]["auth_status"] == pub_mod.HTTP_OK
        assert result["default_run"]["mode"] == "PAUSED"
        assert len(result["default_run"]["columns"]) == pub_mod.BOARD_COLUMN_COUNT
        receipt = result["instrumented_owner_run"]["wire_receipt"]
        assert receipt["seq"] == 1
        assert receipt["outcome"] == "accepted"
        assert receipt["grpc_code"] == "OK"
        assert (
            receipt["request_id"] == result["instrumented_owner_run"]["request_id"]
        )
        check = result["missing_config_check"]
        assert check["exit_code"] == 1
        assert "--config is required" in check["stderr"]
        assert "README.md" in check["stderr"]
        for banned in ("testfixture", "e2e_test", "hosted_story_test"):
            assert banned not in check["stderr"]
        serialized = json.dumps(result)
        assert "should-be-stripped" not in serialized

    def test_rejects_bad_factoryboard_config_behavior(self):
        true_bin = shutil.which("true")
        assert true_bin is not None, "POSIX true binary not found"
        raised = False
        try:
            pub_mod.verify_missing_config_guidance(
                Path(true_bin),
                {"PATH": os.environ.get("PATH", "/usr/bin:/bin")},
            )
        except RuntimeError:
            raised = True
        assert raised, "expected RuntimeError for zero-exit factoryboard"


if __name__ == "__main__":
    unittest.main()
