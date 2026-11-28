import assert from "node:assert/strict";
import test from "node:test";
import { Code, ConnectError } from "@connectrpc/connect";
import { failureMessage } from "./errors.js";

for (const [code, text] of [
  [Code.Unauthenticated, "Access was not accepted"],
  [Code.PermissionDenied, "cannot view"],
  [Code.Unavailable, "unavailable"],
  [Code.DeadlineExceeded, "did not respond"],
] as const) {
  test(`typed failure ${code} has actionable, sanitized presentation`, () => {
    // Arrange
    const error = new ConnectError("private upstream detail", code);
    // Act
    const message = failureMessage(error);
    // Assert
    assert.ok(message.includes(text));
    assert.ok(!message.includes("private upstream detail"));
  });
}

test("unknown failures never render raw errors", () => {
  // Arrange
  const error = new Error("private source path and credential detail");
  // Act
  const message = failureMessage(error);
  // Assert
  assert.match(message, /could not be refreshed/);
  assert.ok(!message.includes("credential"));
});
