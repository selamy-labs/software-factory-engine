// Adapted from the MIT BFF template; see ../PROVENANCE.md.
import { browserLaunchOptions } from "./stack.mjs";

const outputs = process.env.TEST_UNDECLARED_OUTPUTS_DIR;
if (!outputs) throw new Error("Run this acceptance suite through Bazel");

export default {
  globalTeardown: "./coverage.mjs",
  forbidOnly: true,
  fullyParallel: false,
  outputDir: `${outputs}/playwright`,
  reporter: [["list"], ["json", { outputFile: `${outputs}/report.json` }]],
  retries: 0,
  testDir: ".",
  testMatch: "board.spec.mjs",
  timeout: 30000,
  use: {
    browserName: "chromium",
    launchOptions: browserLaunchOptions(),
    viewport: { width: 1280, height: 720 },
    screenshot: "only-on-failure",
    video: process.env.FACTORY_DEMO_RECORDING === "1" ? { mode: "on", size: { width: 1280, height: 720 } } : "off",
  },
  projects: [
    { name: "desktop", grepInvert: /mobile columns/ },
    {
      name: "mobile",
      grep: /mobile columns/,
      use: {
        viewport: { width: 390, height: 844 },
        video: process.env.FACTORY_DEMO_RECORDING === "1" ? { mode: "on", size: { width: 390, height: 844 } } : "off",
      },
    },
  ],
  workers: 1,
};
