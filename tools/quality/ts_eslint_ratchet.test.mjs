import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  checkMonotonic,
  evaluateRatchet,
  lintWorkspaceFiles,
  main,
  marshalRatchet,
  parseEslintResults,
  parseRatchet,
} from "./ts_eslint_ratchet.mjs";

const runfilesDir = process.cwd();
const configPath = path.join(import.meta.dirname, "eslint.config.mjs");

function makeWorkspace(files) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "ts-eslint-test-"));
  fs.copyFileSync(path.join(runfilesDir, "tsconfig.json"), path.join(dir, "tsconfig.json"));
  for (const [rel, content] of Object.entries(files)) {
    const full = path.join(dir, rel);
    fs.mkdirSync(path.dirname(full), { recursive: true });
    fs.writeFileSync(full, content);
  }
  return dir;
}

test("clean TS and test files pass ESLint with zero findings", async () => {
  const ws = makeWorkspace({
    "web/client/clean.ts": `export type Mode = "a" | "b";\nexport function label(m: Mode): string {\n  switch (m) {\n    case "a": return "A";\n    case "b": return "B";\n  }\n}\n`,
    "web/client/clean.test.ts": `declare function test(name: string, fn: () => void): void;\ndeclare function expect(v: unknown): { toBe(x: unknown): void };\ntest("labels a", () => { expect("A").toBe("A"); });\n`,
  });
  try {
    const actual = await lintWorkspaceFiles({
      workspaceDir: ws,
      relFiles: ["web/client/clean.ts", "web/client/clean.test.ts"],
      runfilesDir,
      configPath,
    });
    assert.deepEqual(actual.files, {});
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test("planted violations across all 8 rules fail closed and detect metric bumps", async () => {
  const plantedSrc = [
    `export type State = "open" | "closed" | "paused";`,
    `export function badSwitch(s: State): string { switch (s) { case "open": return "o"; case "closed": return "c"; } return ""; }`,
    `export function badElse(x: boolean): number { if (x) { return 1; } else { return 2; } }`,
    `export function badDepth(a: boolean, b: boolean, c: boolean, d: boolean): number { if (a) { if (b) { if (c) { if (d) { return 1; } } } } return 0; }`,
    `export function badComplexity(x: number): number {`,
    `  if (x === 1) return 1; if (x === 2) return 2; if (x === 3) return 3; if (x === 4) return 4; if (x === 5) return 5;`,
    `  if (x === 6) return 6; if (x === 7) return 7; if (x === 8) return 8; if (x === 9) return 9; if (x === 10) return 10; return 0;`,
    `}`,
  ].join("\n");
  const plantedTest = [
    `test("dup", () => { expect(1).toBe(1); expect(2).toBe(2); });`,
    `test("dup", () => { expect(1).toBe(1); });`,
    `test.only("focused", () => { expect(1).toBe(1); });`,
    `test.skip("disabled", () => { expect(1).toBe(1); });`,
  ].join("\n");
  const ws = makeWorkspace({
    "web/client/planted.ts": plantedSrc,
    "web/client/planted.test.ts": plantedTest,
  });
  try {
    const empty = { version: 1, rules: [], files: {} };
    const actual = await lintWorkspaceFiles({
      workspaceDir: ws,
      relFiles: ["web/client/planted.ts", "web/client/planted.test.ts"],
      runfilesDir,
      configPath,
    });
    const violations = evaluateRatchet(actual, empty);
    for (const rule of [
      "@typescript-eslint/switch-exhaustiveness-check",
      "complexity",
      "max-depth",
      "no-else-return",
      "vitest/max-expects",
      "vitest/no-focused-tests",
      "vitest/no-disabled-tests",
      "vitest/no-identical-title",
    ]) {
      assert.ok(violations.some((v) => v.includes(rule)), `expected ${rule} failure in: ${violations.join("\n")}`);
    }
    const ratchetPath = path.join(ws, "ratchet.json");
    const basePath = path.join(ws, "base.json");
    fs.writeFileSync(basePath, marshalRatchet(empty));
    assert.equal(
      await main(["generate", "--workspace", ws, "--out", ratchetPath, "--config", configPath, "web/client/planted.ts", "web/client/planted.test.ts"]),
      0,
    );
    assert.equal(
      await main(["check", "--workspace", ws, "--ratchet", ratchetPath, "--config", configPath, "web/client/planted.ts", "web/client/planted.test.ts"]),
      0,
    );
    assert.equal(
      await main(["check", "--workspace", ws, "--ratchet", ratchetPath, "--base-ratchet", basePath, "--config", configPath, "web/client/planted.ts", "web/client/planted.test.ts"]),
      1,
    );
    fs.writeFileSync(
      path.join(ws, "web/client/planted.ts"),
      plantedSrc.replace("if (x === 10) return 10;", "if (x === 10) return 10; if (x === 11) return 11;"),
    );
    assert.equal(
      await main(["check", "--workspace", ws, "--ratchet", ratchetPath, "--config", configPath, "web/client/planted.ts", "web/client/planted.test.ts"]),
      1,
    );
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test("ratchet rejects stale ceilings, loosened baselines, and parse errors", () => {
  const base = parseRatchet(
    marshalRatchet({
      version: 1,
      rules: ["complexity", "no-else-return"],
      files: {
        "web/app/App.tsx": { complexity: { count: 1, max: 12, sum: 12 } },
        "web/client/a.ts": { "no-else-return": { count: 1 } },
      },
    }),
  );
  const tighter = {
    version: 1,
    rules: ["complexity", "no-else-return"],
    files: { "web/app/App.tsx": { complexity: { count: 1, max: 11, sum: 11 } } },
  };
  assert.equal(evaluateRatchet(tighter, base).length, 2);
  assert.equal(evaluateRatchet(tighter, base, new Set(["web/app/App.tsx"])).length, 0);
  const loosened = {
    version: 1,
    rules: ["complexity"],
    files: { "web/app/App.tsx": { complexity: { count: 1, max: 13, sum: 13 } } },
  };
  assert.equal(checkMonotonic(loosened, base).length, 1);
  assert.throws(() => parseEslintResults([{ filePath: "/r/a.ts", messages: [{ fatal: true, line: 1, message: "syntax" }] }], "/r"));
  assert.throws(() => parseRatchet('{"version":2,"files":{}}'));
});
