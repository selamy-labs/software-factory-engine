# Local telemetry qualification

This recipe uses OpenTelemetry Collector **Core v0.164.0** as a loopback
OTLP/HTTP protobuf receiver and text viewer for traces, metrics and logs.
It does not deploy or enable telemetry in Cloud Run or Batch. Deployment
enablement requires a separately reviewed configuration and approval.

The collector prints received signals to its log. It provides no indexed
trace UI, persistence guarantee, exact-delivery guarantee or retention proof.
The factory's durable records remain authoritative for business outcomes,
budget, retry, custody and publication. A flush means the SDK attempted to
export queued data; a successful receiver response does not prove backend
retention. Sampling, overflow, shutdown and downstream rejection can lose
telemetry independently of business success.

## Install and start the pinned local viewer

Run from the repository root on Linux amd64. Downloading the public release
requires network access; the running viewer exports only to its local log.
The configuration is `tools/telemetry/collector.yaml`.

```bash
set -euo pipefail
collector_work=$(mktemp -d "${TMPDIR:-/tmp}/factory-collector.XXXXXX")
collector_release=https://github.com/open-telemetry/opentelemetry-collector-releases/releases/download/v0.164.0
collector_archive=otelcol_0.164.0_linux_amd64.tar.gz
curl -fsSL "$collector_release/$collector_archive" -o "$collector_work/$collector_archive"
curl -fsSL "$collector_release/$collector_archive.sha256" -o "$collector_work/upstream.sha256"
collector_expected=5db7cf88c2e73a7fdce02b5fa967fcd5dc73bab00b871d947481918dc5093861
test "$(tr -d '\r\n' < "$collector_work/upstream.sha256")" = "$collector_expected"
printf '%s  %s\n' "$collector_expected" "$collector_work/$collector_archive" | sha256sum -c -
tar -xzf "$collector_work/$collector_archive" -C "$collector_work" otelcol
"$collector_work/otelcol" --version
"$collector_work/otelcol" validate --config=tools/telemetry/collector.yaml
"$collector_work/otelcol" --config=tools/telemetry/collector.yaml > "$collector_work/collector.log" 2>&1 &
collector_pid=$!
printf 'Collector PID=%s; log=%s\n' "$collector_pid" "$collector_work/collector.log"
```

Expected version: `otelcol version 0.164.0`. Inspect the log for
`Everything is ready` and `127.0.0.1:14318` before sending data. A port
collision is a startup failure; do not silently fall back to a different
receiver. The receiver binds only IPv4 loopback; no gRPC receiver or remote
exporter is configured. Requests are bounded to 4 MiB. Each signal pipeline
has a memory limiter, batches at most 128 records, and the debug exporter
has a 256-request memory queue with one consumer and nonblocking overflow.
These settings bound admission buffers; they are not a guarantee of a
fixed process RSS or delivery during a prolonged outage.

The checksum above was compared with the release's official `.sha256`
asset. This detects an unexpected archive; this recipe does not assert
independent signature or build-provenance verification.

## Configure the factory process

`FACTORY_TELEMETRY_CONFIG` is the explicit JSON input at the composition
boundary. Absent configuration leaves telemetry disabled. For local
qualification, set it only for the process under test:

```bash
export FACTORY_TELEMETRY_CONFIG='{"enabled":true,"endpoint":"http://127.0.0.1:14318","sample_rate":1,"queue_size":256,"batch_size":64,"export_timeout_ms":1000,"export_interval_ms":1000,"shutdown_timeout_ms":3000}'
```

Enabled telemetry refuses any ambient environment entry whose name starts
with `OTEL_`, before constructing an SDK provider. This includes empty
entries: remove them from the test process environment. The SDK otherwise
merges resource attributes from the environment and may log malformed raw
values. The factory does not temporarily mutate the process environment or
replace global SDK error handlers. Malformed configuration or an ambient
SDK environment produces a constant refusal diagnostic and leaves
telemetry disabled; business execution continues. Refusal is not a successful
telemetry initialization or export. Verify the diagnostic and receiver
evidence before claiming an enabled configuration works.

The endpoint is the base URL; the SDK selects `/v1/traces`, `/v1/metrics`
and `/v1/logs`. This example selects all traces for a bounded test run;
it is not a production sampling decision. Run the in-process OTLP tests
and the credentialless controller/launcher/publisher fixture with this
configuration. Do not substitute a real issue, model call, paid job or
production publisher invocation for a local smoke test.

Use the collector log as the viewer:

```bash
tail -f "$collector_work/collector.log"
```

Inspect resource service/build/configuration identity, stage names,
trace and span IDs, handoff links, stage counters and correlated log records.
Record the exact source revision, command, process exit status, collector
version, configuration digest and observed signal counts. A startup log,
an empty successful OTLP POST, or a count from a different run is not proof
that the factory SDK exported the required signals.

## Failure and recovery qualification

The decoded-protobuf receiver tests are the assertion boundary. Require
traces, metrics and logs; prove absent/disabled configuration exports
nothing; reject unknown or invalid configuration; demonstrate explicit
zero sampling and config-only endpoint changes. Exercise persisted W3C
handoffs across a process restart, including a legacy record with no
carrier, and verify that untrusted fields cannot replace resource identity.

Exercise receiver outage, queue saturation, HTTP 429/503, partial rejection,
permanent rejection and subsequent recovery. Compare business outcomes,
attempt counts, reservations, intent records and publication results with
the disabled baseline. Measure shutdown against its configured deadline.
Report rejected/dropped/undelivered data honestly; SDK enqueue or transport
success alone is not an acknowledgement that every record was accepted.
Recovered telemetry must never replay business work.

Inject unique prompt, credential, issue-body and tool-argument poison values
into the fixture, then assert they appear in neither decoded exports nor
logs. Assert metric labels have bounded vocabulary, rather than using item
IDs, trace IDs, raw errors or URLs as dimensions. A detailed debug exporter
will print whatever it receives; payload prevention belongs to the factory
allowlist and receiver assertions, not to this viewer.

## Stop and retain only the review evidence

After stopping the factory test process, terminate the collector and wait
for graceful shutdown. Preserve only the sanitized evidence needed for the
review, then remove the temporary viewer directory:

```bash
unset FACTORY_TELEMETRY_CONFIG
kill -TERM "$collector_pid"
wait "$collector_pid"
rm -rf -- "$collector_work"
```

This local proof does not close deployment enablement, reachable-dependency
audit, canonical Bazel/coverage gates or performance acceptance. Record
those independently at the exact candidate revision; do not infer them
from a live collector smoke test.

Primary sources: [Core release v0.164.0](https://github.com/open-telemetry/opentelemetry-collector-releases/releases/tag/v0.164.0),
[debug exporter configuration](https://github.com/open-telemetry/opentelemetry-collector/blob/v0.164.0/exporter/debugexporter/config.go),
and [batch processor configuration](https://github.com/open-telemetry/opentelemetry-collector/blob/v0.164.0/processor/batchprocessor/config.go).

A credentialless SDK-only collector smoke is available after the viewer starts:

```bash
bazelisk test //internal/telemetry:telemetry_test \
  --test_env=FACTORY_TEST_COLLECTOR=http://127.0.0.1:14318 \
  --test_filter=TestCollectorSmoke --test_output=all
```

Enabled telemetry also requires a nonempty trusted `FACTORY_RELEASE` at each
command root. The SDK-only smoke supplies its own fixed test release. A missing
release disables diagnostics rather than exporting an unidentified build.
