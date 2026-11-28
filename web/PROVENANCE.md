# Browser foundation provenance

Selected public code adapted from MIT-licensed
https://github.com/selamy-labs/bazel-protobuf-bff-template at immutable commit
`cf5f070c1fc364d12a759812a5ff702ec506fadc`.

The retained copyright and license are in `LICENSE.bff-template`.

- ADOPT: selected root package pins/lock, pnpm install-script prohibition and
  package-age policy, and TypeScript compiler configuration.
- ADAPT: `web/client/transport.ts` to the generated BoardService descriptor,
  same-origin bearer authentication held only in memory, and a bounded request deadline.
- ADAPT: `web/app/BUILD.bazel`, Vite configuration and HTML entry to one
  production-only board bundle; no test identity or alternate production path.
- ADAPT: `web/e2e/playwright.config.mjs` and browser launch configuration to the
  real same-origin Board BFF fixture. No HTTP interception or fake transport.
- ADAPT: `tools/browser/{defs.bzl,debs.bzl,fonts.conf}` under
  `tools/web/browser` for the pinned Linux browser, libraries, fonts without unused video tooling. Linux libraries are assembled regardless of
  builder OS so the artifact remains usable for isolated Linux execution.

Factory's browser is presentation only. Generated protobuf messages supply all
column assignments, freshness labels and completion evidence. Private source
configuration, upstream credentials and persistence stay behind Core/BFF.

`tools/web/rules_js_coverage.patch` adjusts pinned rules_js 3.5.1's c8 report
option to `excludeAfterRemap: true`. Its original-source manifest lists TypeScript,
but filtering compiled JavaScript before remapping produced an all-zero report.
The patch preserves the same manifest and applies its filter after source-map
remapping. Native Bazel coverage then measured both client production files at
100% (18/18 and 20/20 lines), with all six client tests passing. This is a
measurement correction, not a source exclusion or coverage-floor reduction;
the patch contains only the required upstream context and option change.

Browser coverage uses Playwright's Chromium coverage API and standard
`v8-to-istanbul`/Istanbul reporting. `rollup-plugin-sourcemaps` composes the
compiler maps through Vite, retaining original TypeScript line mappings.
The report selects Factory-owned `web/app` and `web/client` sources from the
bundle; generated protocol code and third-party dependencies have separate
ownership. Missing any application source fails coverage rather than silently
producing an empty report.
