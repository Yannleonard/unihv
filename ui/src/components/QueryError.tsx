// ui/src/components/QueryError.tsx
// The shared ERROR state of a list/detail query: a danger banner carrying the
// server's own message (+ HTTP status and request id) and a retry. Every list
// page renders exactly one of: LoadingFill (loading) · QueryError (failed) ·
// EmptyState (no rows) · the data.

import type { ReactNode } from "react";
import { errorLine } from "../lib/vmNames";
import { IconAlert } from "./icons";
import { ActionButton } from "./ActionButton";

interface Props {
  /** What failed to load, e.g. "the images" → "Could not load the images: …". */
  what?: string;
  error: unknown;
  onRetry?: () => void;
  children?: ReactNode;
}

export function QueryError({ what, error, onRetry, children }: Props) {
  return (
    <div className="banner danger" role="alert">
      <IconAlert size={16} />
      <span style={{ flex: 1, minWidth: 0 }}>
        {what ? `Could not load ${what}: ` : ""}
        {errorLine(error)}
        {children}
      </span>
      {onRetry ? (
        <ActionButton variant="ghost" size="sm" onClick={onRetry}>
          Retry
        </ActionButton>
      ) : null}
    </div>
  );
}

/** Calm notice that a provider cannot serve a list (the server answered 200 []
 *  with an `X-UniHV-Unavailable` reason) — not an error, not "empty". */
export function UnavailableNotice({ reason }: { reason: string }) {
  return (
    <div className="banner neutral" role="status">
      <span>{reason}</span>
    </div>
  );
}
