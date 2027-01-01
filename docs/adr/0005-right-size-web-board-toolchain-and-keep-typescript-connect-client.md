# ADR-0005: Right-Size the Web Board Toolchain and Keep TypeScript + Connect-ES

- **Status**: Proposed
- **Date**: 2026-12-08
- **Related**: [Architecture Review (2026-12)](../architecture-review-2026-12.md), `web/PROVENANCE.md`

## Context

The operating board browser client (`web/app/`, `web/client/`) is **286 lines of production TypeScript/TSX** (`App.tsx`: 196, `useBoard.ts`: 46, `transport.ts`: 20, `errors.ts`: 18, `main.tsx`: 6) rendering a read-only view of `BoardView` columns and cards refreshed every 60 seconds via unary `InspectBoard` Connect RPC.

To build and test those 286 lines, the repository currently maintains:
- `rules_nodejs` 6.7.6, `aspect_rules_js` 3.5.1 (with custom `tools/web/rules_js_coverage.patch`), `aspect_rules_ts` 3.10.1, `pnpm`, React 19.3, ReactDOM 19.3, Vite 8.3, `rollup-plugin-sourcemaps`, Playwright 1.64, `chrome-headless-shell`, pinned Debian Chromium libraries (`tools/web/browser/debs.bzl`), and ~513 manual Bazel targets.
- Yet `web/` still has **zero ESLint / complexity / test-structure linting** (`noUnusedLocals` is off in `tsconfig.json`; 0 `describe` blocks; 28/29 TS/JS tests have >1 assertion).

## Decision

1. **Keep TypeScript + generated Connect-ES (`@connectrpc/connect-web`, `@bufbuild/protobuf`)** as the browser client contract, preserving `specs/002-single-worker-batch-pilot/spec.md:14-15` (same-origin typed Connect client, strict CSP, zero token persistence).
2. **Add lightweight Row 112 gates immediately**: enable `noUnusedLocals` and `noUnusedParameters` in `tsconfig.json`, and add pinned ESLint (`@typescript-eslint`, `complexity`, `sonarjs/cognitive-complexity`, `max-expects`, `no-else-return`) plus `pnpm audit` in `tools/quality/check.sh` and `prek`.
3. **Apply an explicit framework scope gate for React + Vite**:
   - **If interactive operator controls** (job admission, park/unpark, log streaming, review diff viewer) are scheduled for the board within 6 months, **keep React 19 + Vite 8** — the toolchain investment pays off once the UI exceeds ~1,500 LOC.
   - **If the board remains a ≤500 LOC read-only status projection**, replace React + Vite with minimal vanilla TypeScript (or Preact) bundled by `esbuild` (or Go server-rendered HTML if the Connect browser-client requirement is amended), trimming React/Rollup/Vite maintenance overhead.
4. **Migrate `web/app/useBoard.ts` from 60s `setTimeout` polling to Connect Server Streaming (or SSE)** when live operator latency matters, eliminating client timer state and up-to-60s staleness.

## Alternatives Considered

- **Drop TypeScript and render HTML via Go `html/template` + HTMX immediately**: Eliminates the entire JS/TS Bazel toolchain (~513 targets) and ESLint/Playwright-TS maintenance, **but** conflicts with the active specification (`specs/002-single-worker-batch-pilot/spec.md:14-15`: "Its browser uses the same-origin generated Connect client") and requires a spec amendment first.
- **Keep React 19 + Vite 8 unexamined without linting**: Preserves maximum build-graph overhead while leaving TypeScript ungated under Row 112.

## Consequences

- **Positive**: Preserves the typed Protobuf/Connect-ES browser contract and real-browser Playwright proof while closing TypeScript's Row 112 lint gap and tying React/Vite retention to concrete UI roadmap demand.
- **Cost**: Minor `package.json` + Bazel addition for ESLint; streaming upgrade deferred until board interactivity is prioritized.
