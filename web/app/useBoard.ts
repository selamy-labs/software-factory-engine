import { Code, ConnectError } from "@connectrpc/connect";
import { useEffect, useState } from "react";
import type { BoardView } from "../../proto/selamy/factory/v1/board_service_pb.js";
import { createBoardClient } from "../client/transport.js";
import { failureMessage } from "../client/errors.js";

type ViewState = { view?: BoardView; error: string };

export function useBoard(token: string, rejected: () => void): ViewState {
  const [state, setState] = useState<ViewState>({ error: "" });
  useEffect(() => {
    const client = createBoardClient(window.location.origin, token);
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    let refreshMs = 60000;
    async function refresh() {
      try {
        const response = await client.inspectBoard(
          {},
          { signal: controller.signal },
        );
        if (!response.view) throw new Error("Missing board view");
        if (controller.signal.aborted) return;
        refreshMs =
          Number(response.view.refreshInterval?.seconds ?? 60n) * 1000;
        setState({ view: response.view, error: "" });
      } catch (error) {
        if (controller.signal.aborted) return;
        if (ConnectError.from(error).code === Code.Unauthenticated) {
          rejected();
          return;
        }
        setState((previous) => ({ ...previous, error: failureMessage(error) }));
      }
      timer = setTimeout(() => {
        void refresh();
      }, refreshMs);
    }
    void refresh();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [token, rejected]);
  return state;
}
