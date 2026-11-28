// Additional runnable styled UI scenes for coordinator film production.
import { browserLaunchOptions } from "./stack.mjs";

const outputs = process.env.TEST_UNDECLARED_OUTPUTS_DIR;
if (!outputs) throw new Error("Run this suite through Bazel");

export default {
  forbidOnly: true,
  fullyParallel: false,
  outputDir: `${outputs}/playwright`,
  reporter: [["list"], ["json", { outputFile: `${outputs}/report.json` }]],
  retries: 0,
  testDir: ".",
  testMatch: "film_scenes.spec.mjs",
  timeout: 30000,
  use: {
    browserName: "chromium",
    launchOptions: browserLaunchOptions(),
    viewport: { width: 1280, height: 720 },
    screenshot: "only-on-failure",
    video: process.env.FACTORY_DEMO_RECORDING === "1" ? { mode: "on", size: { width: 1280, height: 720 } } : "off",
  },
  projects: [
    { name: "desktop", grepInvert: /tablet 2-column|walkthrough phone/ },
    {
      name: "tablet",
      grep: /tablet 2-column/,
      use: {
        viewport: { width: 1024, height: 768 },
        video: process.env.FACTORY_DEMO_RECORDING === "1" ? { mode: "on", size: { width: 1024, height: 768 } } : "off",
      },
    },
    {
      name: "mobile",
      grep: /walkthrough phone/,
      use: {
        viewport: { width: 390, height: 844 },
        video: process.env.FACTORY_DEMO_RECORDING === "1" ? { mode: "on", size: { width: 390, height: 844 } } : "off",
      },
    },
  ],
  workers: 1,
};
