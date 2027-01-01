// Chromium runs outside the Node test runner; merge its mapped execution separately.
import { copyFile, readdir, readFile } from "node:fs/promises";
import path from "node:path";
import v8ToIstanbul from "v8-to-istanbul";
import coverage from "istanbul-lib-coverage";
import report from "istanbul-lib-report";
import reports from "istanbul-reports";

async function convertEntry(entry, combined) {
  if (!entry.url.endsWith("/main.js")) return;
  const converter = v8ToIstanbul(
    path.resolve(process.env.WEB_DIST, "main.js"),
    0,
    { source: entry.source },
  );
  await converter.load();
  converter.applyCoverage(entry.functions);
  for (const [filename, data] of Object.entries(converter.toIstanbul())) {
    const match = filename
      .replaceAll("\\", "/")
      .match(/(?:^|\/)(web\/(?:app|client)\/[^/]+\.tsx?)$/);
    if (!match) continue; // Third-party/generated bundle code has separate ownership.
    combined.merge({ [match[1]]: { ...data, path: match[1] } });
  }
}

export default async function browserCoverage() {
  const directory = process.env.COVERAGE_DIR;
  if (!directory) return;
  const combined = coverage.createCoverageMap({});
  const files = (await readdir(directory)).filter(
    (name) => name.startsWith("browser-") && name.endsWith(".json"),
  );
  for (const filename of files) {
    const entries = JSON.parse(
      await readFile(path.join(directory, filename), "utf8"),
    );
    for (const entry of entries) await convertEntry(entry, combined);
  }
  for (const source of [
    "web/app/App.tsx",
    "web/app/PortfolioView.tsx",
    "web/app/useBoard.ts",
    "web/app/main.tsx",
  ]) {
    if (!combined.files().includes(source))
      throw new Error(`Browser coverage is missing ${source}`);
  }
  reports
    .create("lcovonly", { file: "browser.lcov" })
    .execute(report.createContext({ dir: directory, coverageMap: combined }));
  if (process.env.COVERAGE_OUTPUT_FILE)
    await copyFile(
      path.join(directory, "browser.lcov"),
      process.env.COVERAGE_OUTPUT_FILE,
    );
}
