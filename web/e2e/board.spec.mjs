// Acceptance uses the generated client against the real Go BFF fixture.
import { expect, test } from "@playwright/test";
import { startBoard } from "./stack.mjs";
import { writeFile } from "node:fs/promises";

const recordingDemo = process.env.FACTORY_DEMO_RECORDING === "1";
const hold = (milliseconds) => recordingDemo ? new Promise((resolve) => setTimeout(resolve, milliseconds)) : Promise.resolve();

let stack;
test.beforeEach(async ({ page }) => {
  stack = await startBoard();
  if (process.env.COVERAGE_DIR)
    await page.coverage.startJSCoverage({ resetOnNavigation: false });
});
test.afterEach(async ({ page }, testInfo) => {
  if (process.env.COVERAGE_DIR) {
    const entries = await page.coverage.stopJSCoverage();
    await writeFile(
      `${process.env.COVERAGE_DIR}/browser-${testInfo.testId}.json`,
      JSON.stringify(entries),
    );
  }
  await hold(4000);
  await stack.close();
});

async function signIn(page, token = stack.token) {
  await page.goto(stack.origin);
  await page.getByLabel("Operator access token").waitFor();
  await hold(1800);
  await page.getByLabel("Operator access token").fill(token);
  await page.getByRole("button", { name: "Open board" }).hover();
  await hold(1800);
  await page.getByRole("button", { name: "Open board" }).click();
}

test("generated client renders Core's paused view and escapes source text", async ({
  page,
}, testInfo) => {
  // Arrange: the real fixture owns synthetic Core records, not a browser stub.
  await page.clock.install();
  await page
    .context()
    .addCookies([
      { name: "ambient-session", value: "synthetic-cookie", url: stack.origin },
    ]);
  const requests = [];
  page.on("request", (request) => requests.push(request));
  // Act
  await signIn(page);
  // Assert
  await expect(page.getByRole("heading", { name: "Up next" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Building" })).toBeVisible();
  await expect(
    page.getByRole("heading", { name: "Review / CI" }),
  ).toBeVisible();
  await expect(page.getByRole("heading", { name: "Done today" })).toBeVisible();
  await expect(page.getByTestId("operating-mode")).toContainText("PAUSED");
  await expect(
    page.getByText('<script>alert("fixture")</script>', { exact: true }),
  ).toBeVisible();
  expect(await page.locator("article script").count()).toBe(0);
  expect(await page.locator('a[href^="javascript:"]').count()).toBe(0);
  const rpc = requests.find((request) =>
    request.url().endsWith("/selamy.factory.v1.BoardService/InspectBoard"),
  );
  expect(rpc).toBeTruthy();
  expect(new URL(rpc.url()).origin).toBe(stack.origin);
  expect(rpc.headers()["authorization"]).toBe(`Bearer ${stack.token}`);
  expect(rpc.headers()["cookie"]).toBeUndefined();
  expect(Number(rpc.headers()["connect-timeout-ms"])).toBeGreaterThan(0);
  expect(Number(rpc.headers()["connect-timeout-ms"])).toBeLessThanOrEqual(2000);
  expect(
    await page.evaluate(() => [localStorage.length, sessionStorage.length]),
  ).toEqual([0, 0]);
  await page.screenshot({
    path: testInfo.outputPath("board-desktop.png"),
    fullPage: true,
  });
  await page.clock.fastForward(60000);
  await expect
    .poll(
      () =>
        requests.filter((request) =>
          request
            .url()
            .endsWith("/selamy.factory.v1.BoardService/InspectBoard"),
        ).length,
    )
    .toBeGreaterThanOrEqual(2);
});

test("generated client reports typed authentication failure", async ({
  page,
}) => {
  // Arrange / Act
  await signIn(page, "invalid-synthetic-token");
  // Assert: a rejected real Connect RPC must not look like an empty healthy board.
  await expect(page.getByRole("alert")).toContainText(
    "Access was not accepted",
  );
  await expect(page.getByRole("heading", { name: "Up next" })).toHaveCount(0);
});

test("mobile columns fit the viewport and sign-out clears private observations", async ({
  page,
}, testInfo) => {
  // Arrange
  // Act
  await signIn(page);
  // Assert
  await expect(page.getByRole("heading", { name: "Done today" })).toBeVisible();
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBe(true);
  await page.screenshot({
    path: testInfo.outputPath("board-mobile.png"),
    fullPage: true,
  });
  await hold(3500);
  await page.getByRole("button", { name: "Sign out" }).hover();
  await hold(1000);
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Up next" })).toHaveCount(0);
});


test("a real BFF outage retains observations with an explicit refresh error", async ({
  page,
}) => {
  // Arrange
  await page.clock.install();
  await signIn(page);
  await expect(page.getByRole("heading", { name: "Up next" })).toBeVisible();
  await hold(3500);
  // Act: stop only this test's real fixture, without intercepting transport.
  await stack.close();
  await page.clock.fastForward(60000);
  // Assert
  await expect(page.getByRole("alert")).toContainText(
    "Showing the last received view",
  );
  await expect(page.getByRole("heading", { name: "Up next" })).toBeVisible();
});

test("generated client renders synthetic epic story tasks PR order and stale proof", async ({
  page,
}) => {
  await stack.close();
  stack = await startBoard("hosted-story-portfolio");
  await signIn(page);

  await expect(page.getByRole("button", { name: "Open project" })).toBeVisible();
  await page.getByRole("button", { name: "Open project" }).click();
  await expect(page.getByRole("button", { name: "Expand epic" })).toBeVisible();
  await page.getByRole("button", { name: "Expand epic" }).click();

  await page.getByRole("button", { name: /Story #3/ }).click();
  const detail = page.locator(".story-detail");
  await expect(detail).toContainText("selamy-labs-bot");
  await expect(detail).toContainText("Task #4a");
  await expect(detail).toContainText("Task #4b");
  await expect(detail).toContainText("#1 · engine-inspect-synthetic-story/1");
  await expect(detail).toContainText("#2 · engine-inspect-synthetic-story/2");
  await expect(detail).toContainText("hosted-16-synthetic-story-inspection.mp4");
  await expect(detail).toContainText("0.9240 (32 frames)");

  await page.getByRole("button", { name: /Story #105/ }).click();
  await expect(detail).toContainText("Missing PR stack");
  await expect(detail).toContainText("Missing proof");
  await expect(page.getByRole("region", { name: "What is still needed" })).toContainText("Missing stack");

  await page.getByRole("button", { name: /Story #107/ }).click();
  await expect(detail).toContainText("STALE RECEIPT");
  await expect(detail).toContainText("0000111122223333444455556666777788889999");

  await page.getByRole("button", { name: "Collapse epic" }).click();
  await expect(page.locator(".story-detail")).toHaveCount(0);
  await page.getByRole("button", { name: "Close project" }).click();
  await expect(page.getByRole("button", { name: "Open project" })).toBeVisible();
});
