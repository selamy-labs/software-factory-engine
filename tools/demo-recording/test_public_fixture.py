"""Unit tests for clean zero-flag public fixture and instrumented owner verification."""
import importlib.util
import json
import os
from pathlib import Path
import shutil
import tempfile
import unittest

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
        runfiles_dir = os.environ.get("RUNFILES_DIR", "") or os.environ.get("TEST_SRCDIR", "")
        workspace = os.environ.get("TEST_WORKSPACE", "_main")
        if runfiles_dir:
            candidates.append(Path(runfiles_dir) / workspace / raw)
    candidates.append(Path(default_rel))
    for path in candidates:
        if path.is_file():
            return path.resolve()
    raise FileNotFoundError(f"Unable to locate binary via {env_var}={raw!r} or {default_rel}")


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
            self.assertEqual(cleaned["PATH"], "/usr/bin:/bin")
            self.assertEqual(cleaned["HOME"], str(home_dir))
            self.assertEqual(cleaned["TMPDIR"], str(home_dir))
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
                self.assertNotIn(blocked, cleaned)

    def test_verifies_real_zero_flag_fixture_instrumented_receipt_and_config_guidance(self):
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
        result = pub_mod.run_public_fixture_verification(
            self.fixture_bin,
            "abc1234",
            run_url="https://github.com/selamy-labs/software-factory-engine/actions/runs/42",
            factoryboard_bin=self.board_bin,
            env=env,
        )
        self.assertFalse(result["credentials_present"])
        self.assertEqual(
            result["commit_url"],
            "https://github.com/selamy-labs/software-factory-engine/commit/abc1234",
        )
        self.assertEqual(result["default_run"]["index_status"], 200)
        self.assertEqual(result["default_run"]["unauth_status"], 401)
        self.assertEqual(result["default_run"]["auth_status"], 200)
        self.assertEqual(result["default_run"]["mode"], "PAUSED")
        self.assertEqual(len(result["default_run"]["columns"]), 4)
        receipt = result["instrumented_owner_run"]["wire_receipt"]
        self.assertEqual(receipt["seq"], 1)
        self.assertEqual(receipt["outcome"], "accepted")
        self.assertEqual(receipt["grpc_code"], "OK")
        self.assertEqual(receipt["request_id"], result["instrumented_owner_run"]["request_id"])
        check = result["missing_config_check"]
        self.assertEqual(check["exit_code"], 1)
        self.assertIn("--config is required", check["stderr"])
        self.assertIn("README.md", check["stderr"])
        for banned in ("testfixture", "e2e_test", "hosted_story_test"):
            self.assertNotIn(banned, check["stderr"])
        serialized = json.dumps(result)
        self.assertNotIn("should-be-stripped", serialized)

    def test_rejects_bad_factoryboard_config_behavior(self):
        true_bin = shutil.which("true")
        self.assertIsNotNone(true_bin, "POSIX true binary not found")
        with self.assertRaises(RuntimeError):
            pub_mod.verify_missing_config_guidance(
                Path(true_bin),
                {"PATH": os.environ.get("PATH", "/usr/bin:/bin")},
            )


if __name__ == "__main__":
    unittest.main()
