# ADR-0002: Unify RPC Transport on Connect and Wire `BoardService` on Core

- **Status**: Proposed
- **Date**: 2026-12-08
- **Related**: [Architecture Review (2026-12)](../architecture-review-2026-12.md)

## Context

`software-factory-engine` defines only 2 Protobuf services with 4 unary RPCs (`FactoryService`: `SubmitJob`, `InspectJob`, `InspectJobArtifact` in `proto/selamy/factory/v1/factory_service.proto`; `BoardService`: `InspectBoard` in `proto/selamy/factory/v1/board_service.proto`), yet currently carries two separate Go RPC stacks and three divergent operator paths:

1. **Dual RPC frameworks**: `core/serve.go` and `cli/cli.go` use `google.golang.org/grpc` v1.84.0 (pulling `xds` and `envoy` transitive dependencies in `go.mod`), while `bff/server.go` and `web/client/transport.ts` use `connectrpc.com/connect/v2` v2.0.1.
2. **Unexposed `BoardService` on `factoryd`**: `core/serve.go:30` registers only `FactoryServiceServer`, not `BoardServiceServer`. Consequently, `cmd/factoryboard/main.go` embeds `core.OpenObserverService` in-process instead of calling Core over RPC, whereas `bff/testfixture` exercises `bff.ServeWithClient` over gRPC.
3. **Host `gh` CLI shelling in `factoryboard`**: `cmd/factoryboard/github.go` invokes `procrun.NewGHProgram()` (`gh api ...`) to read GitHub state, bypassing `internal/github.Client` and relying on ambient host CLI login.
4. **Split CLI mutation path**: `cmd/factoryctl` talks directly to GCS and GitHub for `admit`/`park`, while `cli/cli.go` talks to `FactoryService` over loopback gRPC.

## Decision

1. **Standardize on `connectrpc.com/connect/v2`** for both `FactoryService` and `BoardService` in `core/serve.go`, `cli/cli.go`, and `bff/server.go`. Connect speaks the Connect protocol, standard gRPC, and gRPC-Web over a single `net/http` server, allowing `cli` and `bff` to share one transport library while keeping full gRPC wire compatibility.
2. **Register `BoardService` on `core/serve.go`** so `bff` can connect to a running `factoryd` over loopback RPC (eliminating divergence between `bff/testfixture` and `cmd/factoryboard`).
3. **Replace `cmd/factoryboard/github.go`'s `gh` CLI subprocess with `internal/github.Client`** (removing `procrun.NewGHProgram()` from `tools/go/archcheck/analyzer.go:197`), using explicit App or read-only token credentials configured outside the checkout.
4. **Keep `cmd/factoryctl` direct-GCS admin commands explicitly scoped** to break-glass / cloud-bucket operations (`admit`/`park` when no `factoryd` daemon runs), and share `internal/intake` policy validation without duplicating checks.

## Alternatives Considered

- **Standardize on `google.golang.org/grpc` everywhere**: Cannot directly serve browsers without a separate Envoy or `grpc-web` proxy layer; `bff` already uses Connect to serve `web/client` cleanly from one Go binary.
- **Keep both `google.golang.org/grpc` and `connectrpc.com/connect/v2`**: Works today, but retains unnecessary dependency weight (`grpc` + `xds`/`envoy`) and error-code translation glue (`mapBoardError` in `bff/server.go:63-76`) for 4 unary RPCs.

## Consequences

- **Positive**: One RPC library (`connect/v2`) across Core, BFF, and CLI; single GitHub client (`internal/github.Client`) with no host `gh` binary dependency; uniform RPC boundary between `factoryboard` and `factoryd`.
- **Cost**: Moderate refactor across `core/serve.go`, `cli/cli.go`, `bff/server.go`, `cmd/factoryboard/github.go`, and their tests (~400–600 LOC changed). Direct `google.golang.org/grpc` may remain an indirect dependency only while `cloud.google.com/go/batch` requires it.
