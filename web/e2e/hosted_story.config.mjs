// Hosted story proof across all #48 checklist rows and supported layouts.
import { browserLaunchOptions } from "./stack.mjs";

const outputs = process.env.TEST_UNDECLARED_OUTPUTS_DIR;
if (!outputs) throw new Error("Run this suite through Bazel");

const videoMode = (width, height) =>
  process.env.FACTORY_DEMO_RECORDING === "1" ? { mode: "on", size: { width, height } } : "off";

export default {
  forbidOnly: true,
  fullyParallel: false,
  outputDir: `${outputs}/playwright`,
  reporter: [["list"], ["json", { outputFile: `${outputs}/report.json` }]],
  retries: 0,
  testDir: ".",
  testMatch: "hosted_story.spec.mjs",
  timeout: 30000,
  use: {
    browserName: "chromium",
    launchOptions: browserLaunchOptions(),
    viewport: { width: 1280, height: 720 },
    screenshot: "only-on-failure",
    video: videoMode(1280, 720),
  },
  projects: [
    { name: "desktop", grepInvert: /tablet layout|phone sign-out|phone layout/ },
    {
      name: "tablet",
      grep: /tablet layout/,
      use: {
        viewport: { width: 1024, height: 768 },
        video: videoMode(1024, 768),
      },
    },
    {
      name: "mobile",
      grep: /phone sign-out|phone layout/,
      use: {
        viewport: { width: 390, height: 844 },
        video: videoMode(390, 844),
      },
    },
  ],
  workers: 1,
};
