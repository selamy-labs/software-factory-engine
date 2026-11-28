// Adapted from the MIT BFF template; see ../LICENSE.bff-template and ../PROVENANCE.md.
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { BoardService } from "../../proto/selamy/factory/v1/board_service_pb.js";

export function createBoardClient(baseUrl: string, token: string) {
  const authorize: Interceptor = (next) => (request) => {
    request.header.set("Authorization", `Bearer ${token}`);
    return next(request);
  };
  return createClient(
    BoardService,
    createConnectTransport({
      baseUrl,
      interceptors: [authorize],
      defaultTimeoutMs: 2000,
      fetch: (input, init) => fetch(input, { ...init, credentials: "omit" }),
    }),
  );
}
