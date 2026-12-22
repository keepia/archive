import { useEffect, useState } from "react";
import { readOnceMore } from "./retryRead";

export type Async<T> = { status: "loading" } | { status: "error"; error: Error } | { status: "ok"; data: T };

/**
 * Runs fn whenever deps change; aborts the previous request. `fn` must be a
 * read (a GET): a request the browser cancelled runs once more
 * (readOnceMore, pklnx/archivum#220).
 */
export function useAsync<T>(fn: (signal: AbortSignal) => Promise<T>, deps: unknown[]): Async<T> {
  const [state, setState] = useState<Async<T>>({ status: "loading" });
  useEffect(() => {
    const ctrl = new AbortController();
    setState({ status: "loading" });
    readOnceMore(() => fn(ctrl.signal), ctrl.signal).then(
      (data) => setState({ status: "ok", data }),
      (error: unknown) => {
        if (!ctrl.signal.aborted) setState({ status: "error", error: error instanceof Error ? error : new Error(String(error)) });
      },
    );
    return () => ctrl.abort();
  }, deps);
  return state;
}
