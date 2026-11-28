import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
import test from "node:test";
import { Code, ConnectError } from "@connectrpc/connect";
import { createBoardClient } from "./transport.js";

test("generated client sends bounded bearer RPCs over real HTTP and decodes typed failures", async (t) => {
  // Arrange: a real HTTP peer exercises serialization and network transport.
  const requests: {
    path: string | undefined;
    authorization: string | undefined;
    cookie: string | undefined;
    deadline: number;
  }[] = [];
  const server = createServer((request, response) => {
    requests.push({
      path: request.url,
      authorization: request.headers.authorization,
      cookie: request.headers.cookie,
      deadline: Number(request.headers["connect-timeout-ms"]),
    });
    request.resume();
    if (request.headers.authorization !== "Bearer synthetic-operator") {
      response.writeHead(401, { "content-type": "application/json" });
      response.end(
        JSON.stringify({ code: "unauthenticated", message: "rejected" }),
      );
      return;
    }
    // The default Connect transport uses protobuf's JSON encoding.
    response.writeHead(200, { "content-type": "application/json" });
    response.end("{}");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => {
    server.closeAllConnections();
    server.close();
  });
  const address = server.address();
  assert.ok(address && typeof address !== "string");
  const origin = `http://127.0.0.1:${address.port}`;

  // Act: use the production generated client without replacing fetch.
  const result = await createBoardClient(
    origin,
    "synthetic-operator",
  ).inspectBoard({});
  await assert.rejects(
    createBoardClient(origin, "invalid").inspectBoard({}),
    (error: unknown) =>
      error instanceof ConnectError && error.code === Code.Unauthenticated,
  );

  // Assert: credentials stay in the header and every RPC has the default bound.
  assert.equal(result.view, undefined);
  assert.equal(requests.length, 2);
  assert.equal(requests[0]?.authorization, "Bearer synthetic-operator");
  for (const request of requests) {
    assert.equal(request.path, "/selamy.factory.v1.BoardService/InspectBoard");
    assert.equal(request.cookie, undefined);
    assert.ok(request.deadline > 0 && request.deadline <= 2000);
  }
});
