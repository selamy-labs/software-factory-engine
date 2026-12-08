# ADR-0003: Replace Monolithic `objects.json` `FileStore` and Plan Multi-Worker CAS Sharding

- **Status**: Proposed
- **Date**: 2026-12-08
- **Related**: [Architecture Review (2026-12)](../architecture-review-2026-12.md), Constitution III & VIII

## Context

`internal/store.Store` defines a clean compare-and-swap (CAS) object-store port backed by two production implementations:
- **Cloud (`internal/store/gcs.go`)**: Uses Google Cloud Storage object generations (`IfGenerationMatch`), streaming reads/writes up to 64 MiB.
- **Local (`internal/store/file.go`)**: Stores every object in a single JSON file (`objects.json`, mapping key → `{data (base64), generation, deleted}`), serialized across processes by `syscall.Flock` on `.store.lock` and capped at 32 MiB (`cmd/factoryboard/main.go:87`) or 128 MiB (`cmd/factoryd/main.go:150`).

Additionally, `internal/controller` serializes cloud execution through a single `PilotState` object holding one `active_item` (`K=1`, Constitution VIII).

While adequate for the single-worker pilot (`K=1`), two scaling limits will bite within 12 months:
1. Every `Put` on `store.File` unmarshals, mutates, re-marshals (base64-expanding binary artifacts by ~33%), and rewrites the **entire** store; accumulating attempt artifacts or board snapshots hits the 32–128 MiB hard wall.
2. Increasing worker concurrency (`K > 1`) while routing all claims/observations through one `PilotState` GCS object turns every tick into a single-key CAS contention hotspot.

## Decision

1. **Replace `internal/store/file.go`'s monolithic `objects.json` layout** with either:
   - **Option A (preferred for zero new deps)**: Per-key atomic files (hashed/escaped key → `<key>.bin` + `<key>.meta.json` generation sidecar, fsync + atomic rename, per-key `flock`) — preserves the exact `internal/store.Store` + `RunContractTests` contract with O(1) single-object reads/writes and no base64 bloat; OR
   - **Option B (if local queries/indexing become needed)**: Pure-Go embedded SQLite (`modernc.org/sqlite`) in WAL mode behind `internal/store.Store`.
2. **Keep GCS CAS (`internal/store/gcs.go`) for the `K=1` pilot**, avoiding unnecessary Cloud SQL / Spanner operational overhead today.
3. **Gate any `K > 1` expansion on sharding `PilotState`** into per-slot lease objects (`slots/slot-{n}`) + per-item CAS records (`items/{id}`), preserving Constitution III's fenced epoch model without a global write lock.

## Alternatives Considered

- **Adopt Cloud SQL Postgres or Firestore immediately**: Over-engineered for `K=1` single-worker Batch ticks running every 5 minutes; adds database provisioning, migrations, and connection-pooling burden not yet demanded by throughput.
- **Keep monolithic `objects.json` and raise the 128 MiB limit**: Masks O(N) write amplification and memory spikes on every `Put`/`Get` without solving binary artifact growth.

## Consequences

- **Positive**: Local `factoryd` and `factoryboard` remain fast and bounded as item/artifact history grows; `internal/store.RunContractTests` guarantees identical CAS semantics; clear migration path before lifting `K=1`.
- **Cost**: ~200–300 LOC refactor in `internal/store/file.go` (Option A), zero new external dependencies, and a one-time local state format version check on startup.
