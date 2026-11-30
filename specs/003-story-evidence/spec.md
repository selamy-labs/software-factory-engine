# Story recording publication

A pull request should show the recording of each verified user story, its animated preview, Bright Ratio, exact tested commit and CI attempt. A rerun updates the same comment. Missing stories stay visible as gaps.

The public CI job has read access and emits the `selamy.factory.v1.StoryEvidence` message as ProtoJSON with the recorded media. The producer gets the tested commit from its checkout. The trusted Factory GitHub App checks the native workflow, run, pull request and artifact before writing media into the same repository. Each media link pins a Git commit and inherits repository access.

Concurrent runs use a per-PR Git ref to serialize changes to the comment. A late run preserves the newer receipt. A retry reconciles an acknowledged comment write with the receipt. An abandoned reservation can be recovered after the writer's token expires and the publisher rechecks the Git ref and comment. A verified terminal CI failure updates the same comment with the current head's status. Earlier recordings remain available under their original commit.

The runtime accepts operator-configured repositories, workflow IDs and checkout policies. Deployment and per-repository grants belong in private configuration. See the [one-shot publisher](../../cmd/recording-publisher/README.md).
