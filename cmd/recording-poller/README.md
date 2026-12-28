# Poll PR workflows for story recording publication

The `//infra/image:recording_poller_image` target builds a trusted one-shot Cloud Run Job that inspects configured repositories and triggers `recording-publisher` via Cloud Run Jobs v2 `jobs:run` without exposing publisher credentials to pull request workflows.

## Target policy

Mount a read-only JSON object at `/etc/factory/recording-targets.json` using the same strict schema (`DisallowUnknownFields`) as `cmd/recording-publisher`:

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

## Environment configuration

| Variable | Required | Meaning |
| --- | --- | --- |
| `FACTORY_PROJECT` | yes | GCP project ID hosting the publisher job |
| `FACTORY_REGION` | yes | GCP region hosting the publisher job |
| `FACTORY_RECORDING_PUBLISHER_JOB` | yes | Cloud Run Job name or full `projects/<p>/locations/<r>/jobs/<j>` resource path |
| `FACTORY_PUBLISHER_APP_ID` | yes | Positive integer GitHub App ID |
| `FACTORY_PUBLISHER_APP_KEY_SECRET` | yes | Secret Manager secret reference for the App private key |
| `FACTORY_POLLER_MAX_DISPATCH` | no | Positive integer cap on dispatches per pass (default `10`) |

## Behavior

For each configured repository, the poller mints an ephemeral read-scoped GitHub App installation token (`actions:read`, `contents:read`, `pull_requests:read`), lists open same-repository PRs, verifies completed terminal `pull_request` runs for `workflow_id` and `required_workflow_ids` along with workflow blob pinning (`workflow_blob_sha` or default branch), inspects existing App comments containing `<!-- story-evidence:v1 -->`, skips PRs with an active `demo-evidence/pr-*` `posting` reservation within the 75-minute fence, and dispatches `[repo, pr_number, run_id, run_attempt]` to `jobs:run` when a green run (`workflow_id` and all `required_workflow_ids` succeeded) has no comment yet or when a new green or terminal non-success run supersedes the published metadata (so stale verified comments can be updated). When `workflow_id` finishes non-success on a PR with an existing comment, the poller dispatches without waiting for `required_workflow_ids` to complete, and `recording-publisher` can mark the comment stale even if those runs are missing or still in progress. Target and PR order rotates across passes to prevent an early failing PR from starving later PRs under `FACTORY_POLLER_MAX_DISPATCH`.
