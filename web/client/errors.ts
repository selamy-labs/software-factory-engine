import { Code, ConnectError } from "@connectrpc/connect";

const messages: Partial<Record<Code, string>> = {
  [Code.Unauthenticated]:
    "Access was not accepted. Sign out and check your operator token.",
  [Code.PermissionDenied]: "This identity cannot view the board.",
  [Code.Unavailable]:
    "The board is unavailable. The next refresh will try again.",
  [Code.DeadlineExceeded]:
    "The board did not respond in time. The next refresh will try again.",
};

export function failureMessage(error: unknown): string {
  return (
    messages[ConnectError.from(error).code] ??
    "The board could not be refreshed. The next refresh will try again."
  );
}
