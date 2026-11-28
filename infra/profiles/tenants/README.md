# Tenant policy fixtures

The publisher reads `{owner}.json` from its configured policy directory and requires the `owner` field to match the filename. Each policy specifies the publisher app, billing secret reference, Git identity and trailers, critic identity, operator allowlist, and trusted CI check.

`example-org.json` demonstrates a complete policy. `example-partner.json` leaves its commit identity blank so tests can exercise rejection of an undecided tenant. Both files use synthetic identity and resource values.
