# Fixture task

The pinned spec of the fixture item (T031, SC-002): `model_route: none`, the
deterministic fixture worker and the scripted critic. Admit it with
`--spec specs/002-single-worker-batch-pilot/fixture-task.md`. Admitting a
`fixture:` item against the default spec (`spec.md`, which has no `Scope`) is
refused by `factoryctl admit` before admission (exit 1), preventing wasted Cloud
Batch runs; at the engine/e2e layer below that guard, an item admitted without Scope is
refused C01 by the scripted critic every round and parks (F45). The fixture issue's own
Scope, which P2 enforces, must cover the same path.

The worker appends one line per attempt to the evidence log.

### Scope

specs/002-single-worker-batch-pilot/evidence/fixture.md
