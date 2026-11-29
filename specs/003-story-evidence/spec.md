# Story recording publication

A pull request should show the recording of each verified user story, its animated preview, Bright Ratio, exact tested commit and CI attempt. A rerun updates the same comment. Missing stories stay visible as gaps.

The public CI job has read access and emits the `selamy.factory.v1.StoryEvidence` message as ProtoJSON with the recorded media. The producer gets the tested commit from its checkout. The trusted Factory GitHub App checks the native workflow, run, pull request and artifact before writing media into the same repository. Each media link pins a Git commit and inherits repository access.

Concurrent runs use a per-PR Git ref to serialize changes to the comment. A late run preserves the newer receipt. A retry reconciles an acknowledged comment write with the receipt. If a previous write is ambiguous, the publisher reports the reservation for reconciliation.

The runtime accepts operator-configured repositories, workflow IDs and checkout policies. Deployment and per-repository grants belong in private configuration. See the [one-shot publisher](../../cmd/recording-publisher/README.md).
