# Profile fixtures

These files support credentialless tests and show the expected configuration shape.

- `standard-v1.json` defines worker capacity, time limits, and a synthetic network. Durations use the protobuf JSON format, such as `1800s`. The controller owns retries, so the worker profile sets `max_retry_count` to zero.
- `model-keys.json` maps synthetic tenants to allowed billing secret resource names. The references are fixture data.
- [`tenants/`](tenants/) contains a decided and an undecided tenant policy.

Supply separately maintained profiles and tenant policies when configuring a deployment.
