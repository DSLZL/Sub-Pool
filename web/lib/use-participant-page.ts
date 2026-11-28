"use client";

import { useCallback, useEffect, useState } from "react";
import { createParticipantsClient } from "@sub-pool/contracts/client";
import { connectionFailure } from "./connection-data";
import { requestFailureText } from "./request-id";
import { useApp, useFocusRefresh } from "./store";

type ParticipantPage = Awaited<ReturnType<ReturnType<typeof createParticipantsClient>["list"]>>;
const empty: ParticipantPage = { participants: [], next_after: null };

export function useParticipantPage(active: boolean, poolShares = false) {
  const { auth, isAdmin, refreshSession } = useApp();
  const allowed = active && auth.status === "authenticated" && (isAdmin || !!auth.access?.features.includes("pools"));
  const [filter, setFilter] = useState({ epoch: -1, search: "", after: "" });
  const search = filter.epoch === auth.epoch ? filter.search : "";
  const after = filter.epoch === auth.epoch ? filter.after : "";
  const [revision, setRevision] = useState(0);
  const reload = useCallback(() => setRevision(value => value + 1), []);
  useFocusRefresh(() => { if (allowed) reload(); });
  const owner = JSON.stringify([auth.epoch, search, after, revision, poolShares]);
  const [state, setState] = useState<{ owner: string; page: ParticipantPage; error: string | null }>({
    owner: "", page: empty, error: null,
  });
  useEffect(() => {
    if (!allowed) return;
    const abort = new AbortController();
    const timer = window.setTimeout(() => {
      const client = createParticipantsClient(window.location.origin);
      void client.list({ search: search.trim(), after, limit: 25, ...(poolShares ? { include_pool_shares: true } : {}) }, { signal: abort.signal }).then(page => {
        if (abort.signal.aborted) return;
        if (poolShares && !page.pool_shares || page.next_after === after || page.participants.some(p => p.id === after)
          || new Set(page.participants.map(p => p.id)).size !== page.participants.length) throw new Error("Invalid participant continuation");
        setState({ owner, page, error: null });
      }).catch(error => {
        if (abort.signal.aborted) return;
        const failure = connectionFailure(error);
        setState({ owner, page: empty, error: failure.status === 0 ? requestFailureText(failure.text, "参与者读取不全。") : failure.text });
        if ([401, 403, 404].includes(failure.status)) void refreshSession();
      });
    }, search ? 180 : 0);
    return () => { window.clearTimeout(timer); abort.abort(); };
  }, [allowed, after, owner, poolShares, refreshSession, search]);

  const current = allowed && state.owner === owner;
  return {
    ...(current ? state.page : empty), allowed, ready: current && !state.error, error: current ? state.error : null,
    search, after, reload,
    changeSearch: (search: string) => setFilter({ epoch: auth.epoch, search, after: "" }),
    changePage: (after: string) => setFilter({ epoch: auth.epoch, search, after }),
  };
}
