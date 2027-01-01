# Publish a CI recording

The `//infra/image:recording_publisher_image` target builds a trusted one-shot job. It inspects one completed native workflow attempt (success or terminal non-success), validates any uploaded evidence and updates the Factory App's comment on that PR. A separate operator-controlled deployment selects which repositories, workflows and artifact paths the job can use.

Mount a read-only JSON object at `/etc/factory/recording-targets.json`. Each key is an exact repository name. This example describes a workflow that tests the PR head and uploads to the root of an attempt-specific artifact.

```json
{
  "example-org/example-repo": {
    "app_slug": "example-factory-publisher",
    "workflow_id": 1234,
    "required_workflow_ids": [5678],
    "artifact": "story-evidence-{attempt}",
    "prefix": "",
    "checkout": "head"
  }
}
```

Use `workflow_id` for the workflow that uploads the artifact. When another workflow runs mandatory CI, list its numeric ID in `required_workflow_ids`. In this example the publisher checks that native CI workflow 5678 already has a completed terminal run for the same PR head and base. When all required workflows succeed and the artifact is present, it validates and publishes the story media; on a terminal non-success run (or a green run with an absent artifact), it skips artifact download, records `status.json` on `demo-evidence/pr-*`, and updates the PR comment with a stale-proof notice while keeping the link to any earlier verified recordings. An omitted or empty list suits a producer that runs all mandatory checks itself.

The loader compares the tested workflow file with the default branch. To authorize a reviewed workflow change before merge, set the optional `workflow_blob_sha` to the full Git blob ID of the reviewed file. For an Actions test merge, set `checkout` to `merge`. For evidence in an upload containing additional receipts, set `prefix` to the directory containing the recording envelope. Configure `FACTORY_PUBLISHER_APP_ID` and the `FACTORY_PUBLISHER_APP_KEY_SECRET` Secret Manager reference on the job. The runtime identity needs access to that key. Install the App for each selected repository with Actions read, Contents write and Pull requests write. Protect the `demo-evidence/pr-*` media branches so the publisher is their sole writer.

Invoke the image with four positional arguments, for example `example-org/example-repo 7 98901 2` for PR 7, workflow run 98901, attempt 2. The launcher requests an ephemeral token for that single repository, hands it to the trusted Python writer over an anonymous pipe and prints the resulting comment ID and media commit. No deployment or scheduled invocation is part of public CI.

## Recovering a recording comment

A retry reads the reservation and the actual App comment. An ambiguous write can still be in flight, so the publisher waits 75 minutes from the reservation commit before taking it over. This exceeds the one-hour installation token lifetime and the ten-minute process deadline. A retry then rechecks the ref and restores the confirmed receipt. When a comment was deleted, it verifies the deletion and records the replacement comment ID. Ordinary reruns preserve the original ID.

An unexpected writer or a changed body digest requires operator reconciliation. Quiesce the recording job, compare the last immutable receipt and the native App comment, and preserve the Git ref and its history during repair. A merge-based workflow also needs a new CI run if the base changes before publication and GitHub can no longer establish the original test merge.

Stacked pull requests targeting an open non-default branch must retarget the merged base before publication so GitHub re-synthesizes test-merge parents matching pull_requests[0].base.sha.
