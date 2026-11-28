// Additional runnable styled UI scenes and coherent board walkthroughs.
import { expect, test } from "@playwright/test";
import { startBoard } from "./stack.mjs";

const recordingDemo = process.env.FACTORY_DEMO_RECORDING === "1";
const hold = (ms) => (recordingDemo ? new Promise((resolve) => setTimeout(resolve, ms)) : Promise.resolve());

let stack;
test.afterEach(async () => {
  await hold(2400);
  if (stack) {
    await stack.close();
    stack = undefined;
  }
});

async function signIn(page, token = stack.token) {
  await page.goto(stack.origin);
  await page.getByLabel("Operator access token").fill(token);
  await page.getByRole("button", { name: "Open board" }).click();
}

async function restartOnSameOrigin(scene) {
  const host = new URL(stack.origin).host;
  await stack.close();
  stack = undefined;
  stack = await startBoard(scene, host);
}

test("film scene sign-in screen", async ({ page }, testInfo) => {
  stack = await startBoard("");
  await page.goto(stack.origin);
  await expect(page.getByRole("heading", { name: "Operating board" })).toBeVisible();
  await expect(page.getByText("Read-only access. This board cannot start workers or release the fleet.")).toBeVisible();
  await page.getByLabel("Operator access token").hover();
  await hold(800);
  await page.screenshot({ path: testInfo.outputPath("film-signin.png"), fullPage: true });
});

test("film scene populated paused board", async ({ page }, testInfo) => {
  stack = await startBoard("film-populated");
  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toContainText("PAUSED");
  await expect(page.getByText("worker-1: running")).toBeVisible();
  await expect(page.getByText("Merged into main. Required checks passed.")).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath("film-populated-paused.png"), fullPage: true });
});

test("film scene released read-only board", async ({ page }, testInfo) => {
  stack = await startBoard("film-released");
  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toContainText("RELEASED — board remains read-only");
  await expect(page.getByText("fictional/project: observed")).toBeVisible();
  await expect(page.getByText("worker-1: running")).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath("film-released-readonly.png"), fullPage: true });
});

test("film scene tablet 2-column grid", async ({ page }, testInfo) => {
  stack = await startBoard("film-populated");
  await page.setViewportSize({ width: 1024, height: 768 });
  await signIn(page);
  await expect(page.getByText("PR #204: Hermetic Connect BFF and CLI recordings")).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath("film-tablet-grid.png"), fullPage: true });
});

test("board walkthrough desktop", async ({ page }) => {
  stack = await startBoard("film-populated");
  await page.goto(stack.origin);
  await expect(page.getByRole("heading", { name: "Operating board" })).toBeVisible();
  await hold(1800);

  // Auth rejection followed by operator token recovery.
  await page.getByLabel("Operator access token").fill("invalid-synthetic-token");
  await page.getByRole("button", { name: "Open board" }).click();
  await expect(page.getByRole("alert")).toContainText("Access was not accepted");
  await hold(2200);

  await page.getByLabel("Operator access token").fill(stack.token);
  await page.getByRole("button", { name: "Open board" }).click();
  await expect(page.getByTestId("operating-mode")).toContainText("PAUSED");
  await expect(page.getByText("worker-1: running")).toBeVisible();
  await hold(2800);

  // Degraded stale observation retention when backend rotates to stale snapshot.
  await restartOnSameOrigin("film-stale");
  await signIn(page);
  await expect(page.getByText("worker-1 (stale heartbeat)")).toBeVisible();
  await expect(page.getByText("fictional/project: stale")).toBeVisible();
  await hold(2600);

  // Recovered RELEASED read-only multi-role board and sign-out memory clear.
  await restartOnSameOrigin("film-released");
  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toContainText("RELEASED — board remains read-only");
  await expect(page.getByText("Merged into main. Required checks passed.")).toBeVisible();
  await hold(2800);

  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
});

test("board walkthrough phone", async ({ page }) => {
  await page.clock.install();
  stack = await startBoard("film-populated");
  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toContainText("PAUSED");
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await hold(2400);

  // Real outage retains last received board view on phone viewport.
  const host = new URL(stack.origin).host;
  await stack.close();
  stack = undefined;
  await page.clock.fastForward(60000);
  await expect(page.getByRole("alert")).toContainText("Showing the last received view");
  await hold(2600);

  // Restarted backend rotates core.token, fails closed, and recovers cleanly on re-auth.
  stack = await startBoard("film-released", host);
  await page.clock.fastForward(60000);
  await expect(page.getByRole("alert")).toContainText("Access was not accepted");
  await hold(1800);

  await page.getByLabel("Operator access token").fill(stack.token);
  await page.getByRole("button", { name: "Open board" }).click();
  await expect(page.getByTestId("operating-mode")).toContainText("RELEASED — board remains read-only");
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await hold(2600);
});

test("gap cross-repo sources stale worker and readiness", async ({ page }) => {
  stack = await startBoard("film-multi-repo");
  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toContainText("PAUSED");
  await expect(page.getByText("fictional/project: observed")).toBeVisible();
  await expect(page.getByText("fictional/second: observed")).toBeVisible();
  await expect(page.getByText("worker-1: running")).toBeVisible();
  await expect(page.getByText("worker-2 (stale heartbeat)")).toBeVisible();
  await expect(page.getByText("fictional/second PR #301: Required checks pending")).toBeVisible();
  await expect(page.getByText("Merged into main. Required checks passed.")).toBeVisible();
  await hold(2400);

  await restartOnSameOrigin("film-stale");
  await signIn(page);
  await expect(page.getByText("Workers", { exact: true })).toBeVisible();
  await expect(page.getByText("Unavailable; retained evidence is stale")).toBeVisible();
  await hold(2200);
});

test("gap board reload and core restart recovery", async ({ page }) => {
  stack = await startBoard("film-populated");
  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toContainText("PAUSED");
  await hold(1800);

  await page.reload();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
  await expect(page.getByText("Kept in memory for this tab. Reloading or signing out clears access.")).toBeVisible();
  await hold(1800);

  const staleToken = stack.token;
  await restartOnSameOrigin("film-released");
  await signIn(page, staleToken);
  await expect(page.getByRole("alert")).toContainText("Access was not accepted");
  await hold(1800);

  await page.getByLabel("Operator access token").fill(stack.token);
  await page.getByRole("button", { name: "Open board" }).click();
  await expect(page.getByTestId("operating-mode")).toContainText("RELEASED — board remains read-only");
  await hold(2000);
});
