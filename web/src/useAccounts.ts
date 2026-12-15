import { useCallback, useEffect, useRef, useState } from "react";
import { listAccounts, type AccountsResponse } from "./api";

// Poll quickly while a sync is queued or running, an account is being
// deleted completely or its encryption converts its mail, slowly otherwise so that syncs started by the
// schedule or the CLI show up too. An encryption run that waits (for a
// restored file, the split of an upgrade, its own storage or other work)
// can wait for days, so it counts as active only while it does not wait.
const ACTIVE_MS = 2000;
const IDLE_MS = 30000;

export interface AccountsState {
  data: AccountsResponse | null;
  error: string;
  /** Fetch now, e.g. after a change; also restarts fast polling. */
  reload: () => void;
}

export function isActive(data: AccountsResponse | null): boolean {
  return !!data?.accounts.some((a) => a.sync.state !== "idle" || a.purging || (!!a.encryptionProgress && !a.encryptionProgress.waiting));
}

/** poll false loads the list once and again only on reload (an auditor's, #393). */
export function useAccounts(poll = true): AccountsState {
  const [data, setData] = useState<AccountsResponse | null>(null);
  const [error, setError] = useState("");
  const [tick, setTick] = useState(0);
  const timer = useRef<number | undefined>(undefined);

  const reload = useCallback(() => setTick((n) => n + 1), []);

  useEffect(() => {
    const ctrl = new AbortController();
    listAccounts(ctrl.signal).then(
      (d) => {
        setData(d);
        setError("");
        if (poll) timer.current = window.setTimeout(reload, isActive(d) ? ACTIVE_MS : IDLE_MS);
      },
      (err: unknown) => {
        if (ctrl.signal.aborted) return;
        setError(err instanceof Error ? err.message : String(err));
        if (poll) timer.current = window.setTimeout(reload, IDLE_MS);
      },
    );
    return () => {
      ctrl.abort();
      window.clearTimeout(timer.current);
    };
  }, [tick, reload, poll]);

  return { data, error, reload };
}
