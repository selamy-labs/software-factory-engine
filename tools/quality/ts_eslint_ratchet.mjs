import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { ESLint } from "eslint";

export const RATCHET_VERSION = 1;
export const ENABLED_RULES = [
  "@typescript-eslint/switch-exhaustiveness-check",
  "complexity",
  "max-depth",
  "no-else-return",
  "vitest/max-expects",
  "vitest/no-disabled-tests",
  "vitest/no-focused-tests",
  "vitest/no-identical-title",
];

const METRIC_PATTERNS = {
  complexity: /complexity of (\d+)/,
  "max-depth": /nested too deeply \((\d+)\)/,
  "vitest/max-expects": /assertion calls \((\d+)\)/,
};

export function isMetricRule(ruleId) {
  return Object.prototype.hasOwnProperty.call(METRIC_PATTERNS, ruleId);
}

export function parseMetricScore(ruleId, message) {
  const re = METRIC_PATTERNS[ruleId];
  if (!re) throw new Error(`not a metric rule: ${ruleId}`);
  const m = re.exec(message);
  if (!m) throw new Error(`cannot parse ${ruleId} score from ${JSON.stringify(message)}`);
  const score = Number.parseInt(m[1], 10);
  if (!Number.isInteger(score) || score <= 0) {
    throw new Error(`invalid ${ruleId} score in ${JSON.stringify(message)}`);
  }
  return score;
}

export function normalizeRelPath(filePath, rootDir) {
  const rel = path.isAbsolute(filePath) ? path.relative(rootDir, filePath) : filePath;
  return rel.split(path.sep).join("/").replace(/^\.\//, "");
}

export function parseEslintResults(results, rootDir) {
  const files = {};
  for (const res of results) {
    const relPath = normalizeRelPath(res.filePath, rootDir);
    for (const msg of res.messages) {
      if (msg.fatal || !msg.ruleId) {
        throw new Error(`eslint fatal/parse error in ${relPath}:${msg.line ?? 0}: ${msg.message}`);
      }
      const byRule = (files[relPath] ??= {});
      const entry = (byRule[msg.ruleId] ??= { count: 0 });
      entry.count += 1;
      if (isMetricRule(msg.ruleId)) {
        const score = parseMetricScore(msg.ruleId, msg.message);
        entry.max = Math.max(entry.max ?? 0, score);
        entry.sum = (entry.sum ?? 0) + score;
      }
    }
  }
  return { version: RATCHET_VERSION, rules: [...ENABLED_RULES], files };
}

export function parseRatchet(raw) {
  const parsed = JSON.parse(raw);
  if (!parsed || parsed.version !== RATCHET_VERSION || typeof parsed.files !== "object" || parsed.files === null) {
    throw new Error(`invalid ratchet schema (want version ${RATCHET_VERSION})`);
  }
  for (const [filePath, byRule] of Object.entries(parsed.files)) {
    if (!filePath || filePath.startsWith("/") || filePath.startsWith("..")) {
      throw new Error(`invalid ratchet path ${JSON.stringify(filePath)}`);
    }
    for (const [ruleId, c] of Object.entries(byRule)) {
      if (!c || !Number.isInteger(c.count) || c.count <= 0) {
        throw new Error(`invalid count for ${filePath} ${ruleId}`);
      }
      if (isMetricRule(ruleId) && (!Number.isInteger(c.max) || c.max <= 0 || !Number.isInteger(c.sum) || c.sum < c.max)) {
        throw new Error(`invalid metric bounds for ${filePath} ${ruleId}`);
      }
      if (!isMetricRule(ruleId) && (c.max !== undefined || c.sum !== undefined)) {
        throw new Error(`unexpected metric bounds for ${filePath} ${ruleId}`);
      }
    }
  }
  return parsed;
}

export function marshalRatchet(ratchet) {
  const rules = [...(ratchet.rules ?? ENABLED_RULES)].sort();
  const paths = Object.keys(ratchet.files ?? {}).sort();
  const lines = [
    "{",
    `  "version": ${ratchet.version ?? RATCHET_VERSION},`,
    `  "rules": ${JSON.stringify(rules)},`,
  ];
  if (paths.length === 0) {
    lines.push('  "files": {}', "}");
    return `${lines.join("\n")}\n`;
  }
  lines.push('  "files": {');
  paths.forEach((p, idx) => {
    const sortedRules = {};
    for (const r of Object.keys(ratchet.files[p]).sort()) {
      sortedRules[r] = ratchet.files[p][r];
    }
    const comma = idx + 1 < paths.length ? "," : "";
    lines.push(`    ${JSON.stringify(p)}: ${JSON.stringify(sortedRules)}${comma}`);
  });
  lines.push("  }", "}");
  return `${lines.join("\n")}\n`;
}

export function evaluateRatchet(actual, baseline, scopeSet = null) {
  const violations = [];
  const subset = scopeSet !== null && scopeSet.size > 0;
  const allPaths = [...new Set([...Object.keys(actual.files), ...Object.keys(baseline.files)])].sort();
  for (const filePath of allPaths) {
    if (subset && !scopeSet.has(filePath)) continue;
    const actRules = actual.files[filePath] ?? {};
    const baseRules = baseline.files[filePath] ?? {};
    const allRules = [...new Set([...Object.keys(actRules), ...Object.keys(baseRules)])].sort();
    for (const ruleId of allRules) {
      const got = actRules[ruleId] ?? { count: 0, max: 0, sum: 0 };
      const want = baseRules[ruleId] ?? { count: 0, max: 0, sum: 0 };
      if (got.count > want.count) {
        violations.push(`${filePath} ${ruleId}: violation count ${got.count} exceeds ratchet ceiling ${want.count}`);
      }
      if (isMetricRule(ruleId) && ((got.max ?? 0) > (want.max ?? 0) || (got.sum ?? 0) > (want.sum ?? 0))) {
        violations.push(`${filePath} ${ruleId}: metric ceiling exceeded (actual max=${got.max ?? 0} sum=${got.sum ?? 0} > baseline max=${want.max ?? 0} sum=${want.sum ?? 0})`);
      }
      if (!subset && got.count < want.count) {
        violations.push(`${filePath} ${ruleId}: stale ratchet ceiling (actual count=${got.count} < baseline count=${want.count}; tighten ratchet)`);
      }
      if (!subset && isMetricRule(ruleId) && got.count === want.count && ((got.max ?? 0) < (want.max ?? 0) || (got.sum ?? 0) < (want.sum ?? 0))) {
        violations.push(`${filePath} ${ruleId}: stale metric ceiling (actual max=${got.max ?? 0} sum=${got.sum ?? 0} < baseline max=${want.max ?? 0} sum=${want.sum ?? 0}; tighten ratchet)`);
      }
    }
  }
  return violations.sort();
}

export function checkMonotonic(current, base) {
  const violations = [];
  for (const [filePath, curRules] of Object.entries(current.files)) {
    const baseRules = base.files[filePath] ?? {};
    for (const [ruleId, cur] of Object.entries(curRules)) {
      const was = baseRules[ruleId] ?? { count: 0, max: 0, sum: 0 };
      if (cur.count > was.count) {
        violations.push(`${filePath} ${ruleId}: ratchet count increased ${was.count} -> ${cur.count}`);
      }
      if (isMetricRule(ruleId) && ((cur.max ?? 0) > (was.max ?? 0) || (cur.sum ?? 0) > (was.sum ?? 0))) {
        violations.push(`${filePath} ${ruleId}: ratchet metric ceiling increased (max ${was.max ?? 0}->${cur.max ?? 0}, sum ${was.sum ?? 0}->${cur.sum ?? 0})`);
      }
    }
  }
  return violations.sort();
}

export async function lintWorkspaceFiles({ workspaceDir, relFiles, runfilesDir, configPath }) {
  const sorted = [...new Set(relFiles.map((f) => normalizeRelPath(f, workspaceDir)))].sort();
  if (sorted.length === 0) {
    return { version: RATCHET_VERSION, rules: [...ENABLED_RULES], files: {} };
  }
  const stageDir = fs.mkdtempSync(path.join(os.tmpdir(), "ts-eslint-stage-"));
  try {
    fs.symlinkSync(path.join(runfilesDir, "node_modules"), path.join(stageDir, "node_modules"));
    const protoSrc = path.join(runfilesDir, "proto");
    if (fs.existsSync(protoSrc)) {
      fs.symlinkSync(protoSrc, path.join(stageDir, "proto"));
    }
    const baseTsconfig = path.join(workspaceDir, "tsconfig.json");
    fs.symlinkSync(fs.existsSync(baseTsconfig) ? baseTsconfig : path.join(runfilesDir, "tsconfig.json"), path.join(stageDir, "tsconfig.json"));
    const stagedAbsFiles = [];
    for (const rel of sorted) {
      const src = path.join(workspaceDir, rel);
      const dst = path.join(stageDir, rel);
      fs.mkdirSync(path.dirname(dst), { recursive: true });
      fs.symlinkSync(src, dst);
      stagedAbsFiles.push(dst);
    }
    const tsconfigPath = path.join(stageDir, "tsconfig.eslint.json");
    fs.writeFileSync(
      tsconfigPath,
      JSON.stringify({
        extends: "./tsconfig.json",
        compilerOptions: { noEmit: true, types: ["node"] },
        files: sorted,
      }),
    );
    const stagedConfig = path.join(stageDir, "eslint.config.mjs");
    fs.copyFileSync(configPath, stagedConfig);
    const mod = await import(pathToFileURL(stagedConfig).href);
    const eslint = new ESLint({
      cwd: stageDir,
      overrideConfigFile: true,
      overrideConfig: mod.createConfig(tsconfigPath, stageDir),
    });
    const results = await eslint.lintFiles(stagedAbsFiles);
    return parseEslintResults(results, stageDir);
  } finally {
    fs.rmSync(stageDir, { recursive: true, force: true });
  }
}

function parseCliArgs(argv) {
  const opts = { cmd: argv[0] ?? "", workspace: "", out: "", ratchet: "", baseRatchet: "", config: "", subset: false, files: [] };
  for (let i = 1; i < argv.length; i += 1) {
    const a = argv[i];
    if (a === "--workspace") opts.workspace = argv[++i];
    else if (a === "--out") opts.out = argv[++i];
    else if (a === "--ratchet") opts.ratchet = argv[++i];
    else if (a === "--base-ratchet") opts.baseRatchet = argv[++i];
    else if (a === "--config") opts.config = argv[++i];
    else if (a === "--subset") opts.subset = true;
    else if (a === "--") { opts.files.push(...argv.slice(i + 1)); break; }
    else opts.files.push(a);
  }
  return opts;
}

export async function main(argv = process.argv.slice(2)) {
  const opts = parseCliArgs(argv);
  const runfilesDir = path.resolve(import.meta.dirname, "../..");
  const configPath = opts.config ? path.resolve(opts.config) : path.join(import.meta.dirname, "eslint.config.mjs");
  if (opts.cmd !== "generate" && opts.cmd !== "check") {
    console.error("usage: ts_eslint_ratchet <generate|check> --workspace <dir> [flags] <files...>");
    return 2;
  }
  const actual = await lintWorkspaceFiles({ workspaceDir: opts.workspace, relFiles: opts.files, runfilesDir, configPath });
  if (opts.cmd === "generate") {
    fs.writeFileSync(opts.out, marshalRatchet(actual));
    return 0;
  }
  const baseline = parseRatchet(fs.readFileSync(opts.ratchet, "utf8"));
  const scope = opts.subset ? new Set(opts.files.map((f) => normalizeRelPath(f, opts.workspace))) : null;
  const violations = evaluateRatchet(actual, baseline, scope);
  if (opts.baseRatchet) {
    const base = parseRatchet(fs.readFileSync(opts.baseRatchet, "utf8"));
    violations.push(...checkMonotonic(baseline, base));
  }
  if (violations.length > 0) {
    for (const v of violations) console.error(`ts-eslint: ${v}`);
    console.error(`ts-eslint ratchet failed with ${violations.length} violation(s)`);
    return 1;
  }
  return 0;
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  main().then(
    (code) => { process.exitCode = code; },
    (err) => { console.error(`ts-eslint: ${err instanceof Error ? err.message : String(err)}`); process.exitCode = 1; },
  );
}
