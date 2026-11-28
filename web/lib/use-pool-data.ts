"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { requestFailureText } from "./request-id";
import { createPoolsClient } from "@sub-pool/contracts/client";
import type { PoolContract } from "@sub-pool/contracts/pools";
import { useApp, useFocusRefresh } from "@/lib/store";
import { connectionFailure } from "@/lib/connection-data";
import { readPoolPages, readPoolHistoryPage, readPoolContracts, readPoolMemberPages } from "@/lib/pools-data";

type PoolData = { owner: string; pools: PoolContract[]; poolNext: string | null; history: PoolContract[]; historyNext: string | null; ready: boolean; error: string | null };
const empty: PoolData = { owner: "", pools: [], poolNext: null, history: [], historyNext: null, ready: false, error: null };

export function usePoolData(withHistory = true, { paged = false, active = true, withCurrent = true } = {}) {
  const { auth, isAdmin, refreshSession } = useApp();
  const allowed = active && auth.status === "authenticated" && (isAdmin || !!auth.access?.features.includes("pools"));
  const scopeRevision = auth.access?.user.revision;
  const [data, setData] = useState<PoolData>(empty);
  const [historyCursor, setHistoryCursor] = useState({ epoch: -1, after: "0" });
  const historyAfter = historyCursor.epoch === auth.epoch ? historyCursor.after : "0";
  const [filter, setFilter] = useState({ epoch: -1, after: "", search: "" });
  const poolAfter = filter.epoch === auth.epoch ? filter.after : "", search = filter.epoch === auth.epoch ? filter.search : "";
  const owner = JSON.stringify([auth.epoch, historyAfter, poolAfter, search, paged, withCurrent, withHistory]);
  const request = useRef({ alive: false, generation: 0, abort: new AbortController() });
  const reload = useCallback(async () => {
    if (!allowed || !request.current.alive) return;
    request.current.abort.abort(); request.current.abort = new AbortController();
    const generation = ++request.current.generation, signal = request.current.abort.signal;
    const current = () => request.current.alive && request.current.generation === generation;
    setData({ ...empty, owner });
    try {
      const client = createPoolsClient(window.location.origin);
      const [page, history] = await Promise.all([
        !withCurrent ? { pools: [], next_after: null }
          : paged ? client.list({ after: poolAfter, search: search.trim(), limit: 25 }, { signal })
            : readPoolPages(after => client.list({ after, search: "", limit: 100 }, { signal })).then(pools => ({ pools, next_after: null })),
        withHistory ? readPoolHistoryPage(after => client.history({ id: "", after, limit: 25 }, { signal }), historyAfter) : Promise.resolve(null),
      ]);
      if (page.next_after === poolAfter || page.pools.some(pool => pool.pool_id === poolAfter)) throw new Error("Invalid pool continuation");
      const [pools, contracts] = await Promise.all([
        readPoolContracts(page.pools, item => readPoolMemberPages(client, item, scopeRevision, signal)),
        readPoolContracts(history?.contracts ?? [], item => readPoolMemberPages(client, item, scopeRevision, signal)),
      ]);
      if (current()) setData({ owner, pools, poolNext: page.next_after, history: contracts, historyNext: history?.next_after ?? null, ready: true, error: null });
    } catch (error) {
      if (!current()) return;
      const failure = connectionFailure(error);
      setData({ ...empty, owner, error: failure.status === 0 ? requestFailureText(failure.text, "池记录不全。") : failure.text });
      if ([401, 403, 404].includes(failure.status)) void refreshSession();
    }
  }, [allowed, owner, historyAfter, refreshSession, scopeRevision, withHistory, withCurrent, paged, poolAfter, search]);
  useEffect(() => {
    request.current.alive = true; void reload();
    return () => { request.current.alive = false; request.current.generation++; request.current.abort.abort(); };
  }, [reload]);
  useFocusRefresh(reload);
  return { ...(allowed && data.owner === owner ? data : empty), allowed, reload, historyAfter, poolAfter, search,
    changePoolPage: (after: string) => setFilter({ epoch: auth.epoch, after, search }),
    changeSearch: (search: string) => setFilter({ epoch: auth.epoch, after: "", search }),
    changeHistoryPage: (after: string) => setHistoryCursor({ epoch: auth.epoch, after }) };
}
