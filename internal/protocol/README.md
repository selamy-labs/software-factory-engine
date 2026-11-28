# internal/protocol

**Purpose.** The pure item state machine: `Next(state, event)`, `Terminal`,
`HoldsSlot`. No I/O, so the protocol is property-tested against the
invariants in `specs/002-.../data-model.md` (I1, I5, I9).

**What to read first.** The `transitions` table in `protocol.go`; it is the
executable form of the data model's state diagram.

**API.** `Next`, `Allowed`, `Terminal`, `HoldsSlot`, `Events`, `Event.String`.

**How to use and test.** `bazelisk test //internal/protocol:protocol_test`
(rapid, seed 336). A new transition needs a row in the table, a line in the
diagram, and a property or example test.

**Owner.** Feature 002.
