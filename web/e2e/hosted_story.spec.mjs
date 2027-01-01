// Hosted story proof across every #48 checklist row and supported layout.
import { expect, test } from "@playwright/test";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import path from "node:path";
import { startBoard } from "./stack.mjs";

const recordingDemo = process.env.FACTORY_DEMO_RECORDING === "1";
const hold = (ms) => (recordingDemo ? new Promise((resolve) => setTimeout(resolve, ms)) : Promise.resolve());

let stack;
let tempDirs = [];

test.beforeEach(async () => {
  tempDirs = [];
});

test.afterEach(async () => {
  await hold(1000);
  if (stack) {
    await stack.close();
    stack = undefined;
  }
  for (const dir of tempDirs) {
    await rm(dir, { recursive: true, force: true });
  }
});

async function makeTempDir(prefix) {
  const base = process.env.TEST_TMPDIR || "/tmp";
  const dir = await mkdtemp(path.join(base, prefix));
  tempDirs.push(dir);
  return dir;
}

function trackConnectResponses(page) {
  const responses = [];
  page.on("response", (response) => {
    if (response.url().endsWith("/selamy.factory.v1.BoardService/InspectBoard")) {
      responses.push({
        url: response.url(),
        status: response.status(),
        requestId: response.headers()["x-request-id"] || "",
      });
    }
  });
  return responses;
}

async function readReceipts(receiptPath) {
  try {
    const raw = await readFile(receiptPath, "utf8");
    return raw
      .split("\n")
      .map((line) => line.trim())
      .filter(Boolean)
      .map((line) => JSON.parse(line));
  } catch (err) {
    if (err && err.code === "ENOENT") return [];
    throw err;
  }
}

async function attachAcceptedReceipt(testInfo, responses, receiptPath, note = {}) {
  const receipts = await readReceipts(receiptPath);
  const okHttp = responses.filter((r) => r.status === 200);
  expect(okHttp.length).toBeGreaterThanOrEqual(1);
  for (const r of okHttp) {
    expect(r.requestId).not.toBe("");
    const match = receipts.find((w) => w.request_id === r.requestId && w.outcome === "accepted");
    expect(match).toBeTruthy();
  }
  await testInfo.attach("wire-receipt", {
    body: JSON.stringify({ kind: "accepted_correlated", httpResponses: responses, ownerReceipts: receipts, ...note }, null, 2),
    contentType: "application/json",
  });
  return receipts;
}

async function attachZeroCallReceipt(testInfo, responses, receiptPath, note = {}) {
  const receipts = await readReceipts(receiptPath);
  expect(receipts.length).toBe(0);
  await testInfo.attach("wire-receipt", {
    body: JSON.stringify({ kind: "zero_call_denied", httpResponses: responses, ownerReceipts: receipts, ...note }, null, 2),
    contentType: "application/json",
  });
}

async function signIn(page, token = stack.token) {
  await page.goto(stack.origin);
  await page.getByLabel("Operator access token").fill(token);
  await page.getByRole("button", { name: "Open board" }).click();
}

test("hosted 01 read the four work columns", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-01-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-released", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByRole("heading", { name: "Up next" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Building" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Review / CI" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Done today" })).toBeVisible();
  await expect(page.getByRole("region", { name: "Building" })).toContainText("worker-1: running");
  await expect(page.getByRole("region", { name: "Review / CI" })).toContainText("PR #204");
  await expect(page.getByRole("region", { name: "Done today" })).toContainText("Merged into main. Required checks passed.");
  await expect(page.getByRole("region", { name: "Done today" })).not.toContainText("PR #204");
  await hold(1800);

  const receipts = await attachAcceptedReceipt(testInfo, responses, receiptPath);
  expect(receipts[0].columns.map((c) => c.count)).toEqual([1, 1, 1, 1]);
});

test("hosted 02 cross-repo health duplicates and future heartbeats", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-02-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("hosted-cross-repo", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByText("fictional/project: observed")).toBeVisible();
  await expect(page.getByText("fictional/second: stale or invalid observation time")).toBeVisible();
  await expect(page.getByText("fictional/unavailable: unavailable — no observation")).toBeVisible();
  await expect(page.getByText("worker-2 (stale heartbeat)")).toBeVisible();
  await expect(page.locator(".work-card", { hasText: "fictional/second #201" })).toHaveCount(1);
  await expect(page.getByRole("region", { name: "Review / CI" })).toContainText("fictional/second PR #302");
  await expect(page.getByRole("region", { name: "Done today" })).not.toContainText("PR #302");
  await hold(2000);

  await attachAcceptedReceipt(testInfo, responses, receiptPath);
});

test("hosted 03 unauthenticated sign-in screen", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-03-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath });

  await page.goto(stack.origin);
  await expect(page.getByRole("heading", { name: "Operating board" })).toBeVisible();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
  await expect(page.getByRole("button", { name: "Open board" })).toBeDisabled();
  await expect(page.getByText("Read-only access. This board cannot start workers or release the fleet.")).toBeVisible();
  await expect(page.locator("section.work-column")).toHaveCount(0);
  await hold(1600);

  expect(responses.length).toBe(0);
  await attachZeroCallReceipt(testInfo, responses, receiptPath, { reason: "unauthenticated sign-in prompt makes zero RPC calls" });
});

test("hosted 04 invalid or expired session rejected with zero owner calls", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-04-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath });

  await signIn(page, "invalid-or-expired-session-token");
  await expect(page.getByRole("alert")).toContainText("Access was not accepted or has expired");
  await expect(page.locator("section.work-column")).toHaveCount(0);
  await hold(1800);

  expect(responses.length).toBe(1);
  expect(responses[0].status).toBe(401);
  await attachZeroCallReceipt(testInfo, responses, receiptPath, { reason: "BFF auth interceptor rejected request before calling gRPC owner" });
});

test("hosted 05 phone sign-out clears session and prevents further reads", async ({ page }, testInfo) => {
  await page.clock.install();
  const dir = await makeTempDir("hosted-05-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByRole("heading", { name: "Done today" })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await hold(1600);

  const beforeSignOutReceipts = await readReceipts(receiptPath);
  expect(beforeSignOutReceipts.length).toBeGreaterThanOrEqual(1);

  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
  await expect(page.locator("section.work-column")).toHaveCount(0);
  expect(await page.evaluate(() => [localStorage.length, sessionStorage.length])).toEqual([0, 0]);
  await hold(1000);

  // Advance timer, reload, and probe endpoint without re-entering credentials: old tab session cannot read.
  await page.clock.fastForward(60000);
  await page.reload();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
  const unauthStatus = await page.evaluate(async () => {
    const res = await fetch("/selamy.factory.v1.BoardService/InspectBoard", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    });
    return res.status;
  });
  expect(unauthStatus).toBe(401);
  await hold(1000);

  const afterReceipts = await readReceipts(receiptPath);
  expect(afterReceipts.length).toBe(beforeSignOutReceipts.length);
  await testInfo.attach("wire-receipt", {
    body: JSON.stringify({
      kind: "phone_signout_revoked",
      httpResponses: responses,
      ownerCallsBeforeSignOut: beforeSignOutReceipts.length,
      ownerCallsAfterSignOut: afterReceipts.length - beforeSignOutReceipts.length,
      postSignOutFetchStatus: unauthStatus,
    }, null, 2),
    contentType: "application/json",
  });
});

test("hosted 06 desktop layout 1280x720", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-06-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByRole("heading", { name: "Done today" })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  const boxes = await page.locator("section.work-column").evaluateAll((els) => els.map((e) => e.getBoundingClientRect()));
  expect(boxes.length).toBe(4);
  expect(new Set(boxes.map((b) => Math.round(b.y))).size).toBe(1);
  await hold(1600);

  await attachAcceptedReceipt(testInfo, responses, receiptPath, { viewport: "1280x720" });
});

test("hosted 07 tablet layout 1024x768", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-07-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByRole("heading", { name: "Done today" })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  const boxes = await page.locator("section.work-column").evaluateAll((els) => els.map((e) => e.getBoundingClientRect()));
  expect(boxes.length).toBe(4);
  expect(new Set(boxes.map((b) => Math.round(b.y))).size).toBe(2);
  await hold(1600);

  await attachAcceptedReceipt(testInfo, responses, receiptPath, { viewport: "1024x768" });
});

test("hosted 08 phone layout 390x844", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-08-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByRole("heading", { name: "Done today" })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  const boxes = await page.locator("section.work-column").evaluateAll((els) => els.map((e) => e.getBoundingClientRect()));
  expect(boxes.length).toBe(4);
  expect(new Set(boxes.map((b) => Math.round(b.y))).size).toBe(4);
  await hold(1600);

  await attachAcceptedReceipt(testInfo, responses, receiptPath, { viewport: "390x844" });
});

test("hosted 09 read paused fleet", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-09-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toHaveText("PAUSED");
  await expect(page.getByText("Observation only", { exact: true })).toBeVisible();
  await expect(page.locator("button")).toHaveCount(1);
  await hold(1600);

  const receipts = await attachAcceptedReceipt(testInfo, responses, receiptPath);
  expect(receipts[0].mode).toBe("PAUSED");
});

test("hosted 10 read released board without dispatch controls", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-10-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-released", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toHaveText("RELEASED — board remains read-only");
  await expect(page.getByText("Observation only", { exact: true })).toBeVisible();
  const buttons = await page.locator("button").allInnerTexts();
  expect(buttons).toEqual(["Sign out"]);
  await hold(1600);

  const receipts = await attachAcceptedReceipt(testInfo, responses, receiptPath);
  expect(receipts[0].mode).toBe("RELEASED — board remains read-only");
});

test("hosted 11 lose and recover browser connection", async ({ page }, testInfo) => {
  await page.clock.install();
  const dir = await makeTempDir("hosted-11-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("film-populated", "", { receiptLog: receiptPath, outageCall: 2 });

  await signIn(page);
  await expect(page.getByRole("heading", { name: "Up next" })).toBeVisible();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await hold(1500);

  await page.clock.fastForward(60000);
  await expect(page.getByRole("alert")).toContainText("Showing the last received view. Its observations may be stale.");
  await expect(page.getByRole("heading", { name: "Up next" })).toBeVisible();
  await hold(1500);

  await page.clock.fastForward(60000);
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(page.getByText("Healthy repo observed issue #101 (recovered refresh pass 1)")).toBeVisible();
  await hold(1600);

  const receipts = await readReceipts(receiptPath);
  expect(receipts.map((r) => r.outcome)).toEqual(["accepted", "degraded_outage", "accepted"]);
  expect(responses.map((r) => r.status)).toEqual([200, 503, 200]);
  for (let i = 0; i < responses.length; i++) {
    expect(receipts[i].request_id).toBe(responses[i].requestId);
  }
  await testInfo.attach("wire-receipt", {
    body: JSON.stringify({ kind: "degraded_recovered", httpResponses: responses, ownerReceipts: receipts }, null, 2),
    contentType: "application/json",
  });
});

test("hosted 12 reload after observer restart preserves snapshot and pause", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-12-");
  const stateDir = path.join(dir, "state");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);

  stack = await startBoard("film-populated", "", { stateDir, receiptLog: receiptPath });
  const host = new URL(stack.origin).host;
  await signIn(page);
  await expect(page.getByTestId("operating-mode")).toHaveText("PAUSED");
  await expect(page.getByText("Add bounded retry jitter to batch worker")).toBeVisible();
  await hold(1400);

  const firstToken = stack.token;
  await stack.close();
  stack = undefined;
  stack = await startBoard("film-released", host, { stateDir, receiptLog: receiptPath });
  expect(stack.token).not.toBe(firstToken);

  await page.reload();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
  await signIn(page, stack.token);
  await expect(page.getByTestId("operating-mode")).toHaveText("PAUSED");
  await expect(page.getByText("Add bounded retry jitter to batch worker")).toBeVisible();
  await expect(page.getByText("PR #203: Persist fail-closed pause state across restarts")).toBeVisible();
  await hold(1600);

  const receipts = await attachAcceptedReceipt(testInfo, responses, receiptPath, { persistentStateDir: true });
  expect(receipts.length).toBeGreaterThanOrEqual(2);
  expect(receipts.every((r) => r.mode === "PAUSED")).toBe(true);
});

test("hosted 13 read evidence links safely", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-13-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("hosted-safe-links", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByText('<script>alert("xss")</script> Safe escaped title', { exact: true })).toBeVisible();
  await expect(page.locator("article script")).toHaveCount(0);
  const links = await page.locator(".work-card a").evaluateAll((els) =>
    els.map((a) => ({ href: a.getAttribute("href"), rel: a.getAttribute("rel"), text: a.textContent })),
  );
  expect(links).toEqual([
    { href: "https://github.com/fictional/project/issues/101", rel: "noreferrer", text: "Approved link: Safe evidence issue #101" },
  ]);
  await expect(page.locator('a[href^="javascript:"]')).toHaveCount(0);
  await hold(1600);

  await attachAcceptedReceipt(testInfo, responses, receiptPath);
});

test("hosted 14 single source fails preserves healthy source", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-14-");
  const stateDir = path.join(dir, "state");
  const healthyReceiptPath = path.join(dir, "receipts-healthy.jsonl");
  const failureReceiptPath = path.join(dir, "receipts-failure.jsonl");
  const responses = trackConnectResponses(page);

  // Positive control: both sources refresh cleanly and render without STALE markers.
  stack = await startBoard("film-multi-repo-healthy", "", { stateDir, receiptLog: healthyReceiptPath });
  const host = new URL(stack.origin).host;
  await signIn(page);
  await expect(page.getByText("fictional/project: observed")).toBeVisible();
  await expect(page.getByText("fictional/second: observed")).toBeVisible();
  await expect(page.locator(".sources strong", { hasText: "Workers" })).toHaveCount(0);
  await expect(page.getByText("Healthy repo observed issue #101", { exact: true })).toBeVisible();
  await expect(page.getByText("fictional/second #201: Healthy secondary issue", { exact: true })).toBeVisible();
  await expect(page.locator(".work-card", { hasText: "fictional/second #201: Healthy secondary issue" })).not.toContainText("STALE — ");
  await hold(1400);
  const healthyResponses = responses.splice(0, responses.length);

  // Failure injection only in supporting fake for fictional/second; healthy source refreshes live.
  await stack.close();
  stack = undefined;
  stack = await startBoard("film-single-source-failure", host, { stateDir, receiptLog: failureReceiptPath });
  await page.reload();
  await expect(page.getByLabel("Operator access token")).toBeVisible();
  await signIn(page, stack.token);
  await expect(page.getByText("fictional/project: observed")).toBeVisible();
  await expect(page.getByText("fictional/second: stale — refresh unavailable or incomplete")).toBeVisible();
  await expect(page.locator(".sources strong", { hasText: "Workers" })).toHaveCount(0);
  await expect(page.getByText("Healthy repo observed issue #101 (recovered refresh pass 1)", { exact: true })).toBeVisible();
  await expect(page.getByText("PR #204: Healthy source green review (recovered refresh pass 1)", { exact: true })).toBeVisible();
  await expect(page.locator(".work-card", { hasText: "Healthy repo observed issue #101 (recovered refresh pass 1)" })).not.toContainText("STALE — ");
  await expect(page.locator(".work-card", { hasText: "PR #204: Healthy source green review (recovered refresh pass 1)" })).not.toContainText("STALE — ");
  await expect(page.locator(".work-card", { hasText: "fictional/second #201: Healthy secondary issue" })).toContainText("STALE — ");
  await expect(page.locator(".work-card", { hasText: "fictional/second PR #301: Healthy secondary review" })).toContainText("STALE — ");
  await hold(1600);
  const failureResponses = responses.splice(0, responses.length);

  const healthyReceipts = await readReceipts(healthyReceiptPath);
  const failureReceipts = await readReceipts(failureReceiptPath);
  for (const [resps, recs] of [
    [healthyResponses, healthyReceipts],
    [failureResponses, failureReceipts],
  ]) {
    const ok = resps.filter((r) => r.status === 200);
    expect(ok.length).toBeGreaterThanOrEqual(1);
    for (const r of ok) {
      expect(r.requestId).not.toBe("");
      expect(recs.find((w) => w.request_id === r.requestId && w.outcome === "accepted")).toBeTruthy();
    }
  }
  expect(healthyReceipts.some((r) => (r.fake_calls || []).some((c) => c.repository === "fictional/second" && c.outcome === "ok"))).toBe(true);
  expect(failureReceipts.some((r) => (r.fake_calls || []).some((c) => c.repository === "fictional/project" && c.outcome === "ok"))).toBe(true);
  expect(failureReceipts.some((r) => (r.fake_calls || []).some((c) => c.repository === "fictional/second" && c.outcome === "failed"))).toBe(true);

  await testInfo.attach("wire-receipt", {
    body: JSON.stringify({
      kind: "single_source_failure_correlated",
      healthyControl: { httpResponses: healthyResponses, ownerReceipts: healthyReceipts },
      singleSourceFailure: { httpResponses: failureResponses, ownerReceipts: failureReceipts },
    }, null, 2),
    contentType: "application/json",
  });
});

async function runControlPhase(page, responses, dir, scene, expectedControl, expectedMode, host = "") {
  const receiptFile = `${expectedControl}-receipts.jsonl`;
  const receiptPath = path.join(dir, receiptFile);
  const start = responses.length;
  stack = await startBoard(scene, host, { receiptLog: receiptPath });
  const boundHost = host || new URL(stack.origin).host;
  await signIn(page, stack.token);
  await expect(page.getByTestId("operating-mode")).toHaveText(expectedMode);
  await expect(page.getByText("Observation only", { exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Up next" })).toBeVisible();
  await expect(page.locator("button")).toHaveCount(1);
  await hold(1100);

  const httpResponses = responses.slice(start);
  const ownerReceipts = await readReceipts(receiptPath);
  const okHttp = httpResponses.filter((r) => r.status === 200);
  expect(okHttp.length).toBeGreaterThanOrEqual(1);
  expect(ownerReceipts.length).toBeGreaterThanOrEqual(1);
  for (const r of okHttp) {
    expect(r.requestId).not.toBe("");
    const match = ownerReceipts.find(
      (w) =>
        w.request_id === r.requestId &&
        w.outcome === "accepted" &&
        w.scene === scene &&
        w.control === expectedControl &&
        w.mode === expectedMode,
    );
    expect(match).toBeTruthy();
  }
  return { boundHost, payload: { scene, control: expectedControl, receiptFile, httpResponses, ownerReceipts } };
}

test("hosted 15 missing and malformed pause control fail closed", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-15-");
  const responses = trackConnectResponses(page);

  const missing = await runControlPhase(page, responses, dir, "film-control-missing", "missing", "PAUSED — control unavailable");
  await stack.close();
  stack = undefined;

  const malformed = await runControlPhase(page, responses, dir, "film-control-malformed", "malformed", "PAUSED — control unavailable", missing.boundHost);
  await stack.close();
  stack = undefined;

  const positiveReleased = await runControlPhase(page, responses, dir, "film-released", "released", "RELEASED — board remains read-only", missing.boundHost);

  await testInfo.attach("wire-receipt", {
    body: JSON.stringify(
      {
        kind: "control_fail_closed_phases",
        phases: {
          missing: missing.payload,
          malformed: malformed.payload,
          positive_released: positiveReleased.payload,
        },
      },
      null,
      2,
    ),
    contentType: "application/json",
  });
});

test("hosted 16 inspect synthetic epic story tasks pr order and stale proof", async ({ page }, testInfo) => {
  const dir = await makeTempDir("hosted-16-");
  const receiptPath = path.join(dir, "receipts.jsonl");
  const responses = trackConnectResponses(page);
  stack = await startBoard("hosted-story-portfolio", "", { receiptLog: receiptPath });

  await signIn(page);
  await expect(page.getByRole("button", { name: "Open project" })).toBeVisible();
  await hold(900);

  await page.getByRole("button", { name: "Open project" }).click();
  await expect(page.getByRole("button", { name: "Expand epic" })).toBeVisible();
  await hold(900);

  await page.getByRole("button", { name: "Expand epic" }).click();
  await page.getByRole("button", { name: /Story #3/ }).click();
  const detail = page.locator(".story-detail");
  await expect(detail).toContainText("selamy-labs-bot");
  await expect(detail).toContainText("Task #4a");
  await expect(detail).toContainText("Task #4b");
  await expect(detail).toContainText("Pinned base commit a1b2c3d4");
  await expect(detail).toContainText("#1 · engine-inspect-synthetic-story/1");
  await expect(detail).toContainText("#2 · engine-inspect-synthetic-story/2");
  await expect(detail).toContainText("hosted-16-synthetic-story-inspection.mp4");
  await expect(detail).toContainText("0.9240 (32 frames)");
  await hold(1200);

  await page.getByRole("button", { name: /Story #105/ }).click();
  await expect(detail).toContainText("Missing PR stack");
  await expect(detail).toContainText("Missing proof");
  await expect(page.getByRole("region", { name: "What is still needed" })).toContainText("Missing stack");
  await hold(1100);

  await page.getByRole("button", { name: /Story #107/ }).click();
  await expect(detail).toContainText("STALE RECEIPT");
  await expect(detail).toContainText("0000111122223333444455556666777788889999");
  await hold(1100);

  const receipts = await attachAcceptedReceipt(testInfo, responses, receiptPath, { story: "#3", task: "#4" });
  expect(receipts[0].projects).toBe(1);
});
