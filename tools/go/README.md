# tools/go

**Purpose.** The `nogo` analyzer set (vet + staticcheck) attached to the Go
SDK, and `tools.go`, which pins tool and runtime modules in `go.mod`.

**What to read first.** `BUILD.bazel` (`go_quality_nogo`).

**How to use and test.** Runs on every Go build. Add an analyzer to
`STATICCHECK_ANALYZERS`; add a module import to `tools.go` when `go mod
tidy` would otherwise drop it.

**Owner.** Feature 002.
