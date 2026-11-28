# Software Factory Engine

Accept a reviewable work item, atomically reserve bounded execution capacity,
and retain a durable receipt for each attempt. A work item carries its
repository, pinned base, acceptance criteria, and allowed paths. An operator
supplies repo policy and selection, identities, and budgets through private
configuration.

## Public interfaces

- Core exposes typed admission, job inspection and artifact inspection over
  authenticated gRPC. Repeated admission with the same key and payload is
  idempotent. A conflicting payload fails.
- The board exposes typed read-only queries through the Go Connect BFF. Its
  browser uses the same-origin generated Connect client. The BFF relays
  Core's authorized observations and preserves stale and failed source
  states. It does not own the scheduler or job state.
- The operator CLI uses the existing authenticated gRPC contract and reports
  command and job failures explicitly.

## Delivery gates

A worker produces bounded, fenced attempt output. The publisher verifies the
attempt and still-current target before publication, and no review result or
check from an unrelated revision qualifies an item. Privileged publication
and deployment depend on separately supplied policy and approval.

Public CI uses synthetic identities, policies, data and local service
implementations. Browser proof reaches the real BFF and the test gRPC owner.
The native CLI proof reaches the actual loopback Core service.
