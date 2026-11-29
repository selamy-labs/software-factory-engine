import io
import unittest

from publish_recording import arguments, run


class TrustedInvocationTest(unittest.TestCase):
    def setUp(self):
        self.args = arguments(["--repo", "example/widgets", "--app-slug", "example-publisher", "--app-id", "123", "--pr", "4", "--run", "5",
                               "--attempt", "2", "--workflow-id", "6", "--required-workflow-id", "17", "--required-workflow-id", "18", "--artifact", "story-evidence-2",
                               "--prefix", "receipt", "--checkout", "merge"])

    def test_binds_the_native_result_and_cleans_the_extraction(self):
        credential = "ephemeral-test-value"
        bound = {}
        evidence = {"stories": []}

        class API:
            def verify_bot(_, slug, app_id):
                self.assertEqual((slug, app_id), ("example-publisher", 123))

        api_client = API()

        def make_api(value):
            self.assertEqual(value, credential)
            return api_client

        def load(api, **kw):
            self.assertIs(api, api_client)
            self.assertEqual(kw["repo"], "example/widgets")
            self.assertEqual(kw["workflow_id"], 6)
            self.assertEqual(kw["required_workflow_ids"], (17, 18))
            kw["gate_versions"].update({"17": [21, 2], "18": [507, 1]})
            self.assertEqual(kw["checkout_mode"], "merge")
            self.assertEqual(kw["artifact_name"], "story-evidence-2")
            self.assertEqual(kw["evidence_prefix"], "receipt")
            bound["path"] = kw["destination"]
            (bound["path"] / "sample").write_text("media")
            return evidence, "2026-01-01T00:00:00Z", "a" * 40, "success"

        def publish(api, repo, pr, payload, directory, **kw):
            self.assertEqual((api, repo, pr, payload), (api_client, "example/widgets", 4, evidence))
            self.assertEqual((directory / "sample").read_text(), "media")
            self.assertEqual(kw, dict(app_id=123, run_created_at="2026-01-01T00:00:00Z",
                                      current_head="a" * 40, conclusion="success", gate_versions={"17": [21, 2], "18": [507, 1]}))
            return {"comment_id": 9}

        self.assertEqual(run(self.args, io.StringIO(credential), make_api=make_api,
                             load_run=load, publish=publish), {"comment_id": 9})
        self.assertFalse(bound["path"].exists())

    def test_bad_credential_never_reaches_api(self):
        for value in ("", "value\n", "x" * 8193):
            with self.subTest(length=len(value)), self.assertRaises(ValueError):
                run(self.args, io.StringIO(value), make_api=self.fail, load_run=self.fail, publish=self.fail)


if __name__ == "__main__":
    unittest.main()
