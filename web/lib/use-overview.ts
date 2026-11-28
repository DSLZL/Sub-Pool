"use client";

import { useCallback, useEffect, useState } from "react";
import { createOverviewClient } from "@sub-pool/contracts/client";
import type { ConsoleOverview } from "@sub-pool/contracts/overview";
import { useApp, useFocusRefresh } from "./store";
import { connectionFailure } from "./connection-data";
import { requestFailureText } from "./request-id";

export function useOverview(walletAfter: string) {
  const { auth, refreshSession } = useApp();
  const access = auth.access;
  const [refresh, setRefresh] = useState(0);
  const reload = useCallback(() => setRefresh(revision => revision + 1), []);
  useFocusRefresh(reload);
  const owner = `${auth.epoch}:${access?.user.revision}:${walletAfter}:${refresh}`;
  const [state, setState] = useState<{ owner: string; data: ConsoleOverview | null; error: string | null }>({
    owner: "", data: null, error: null,
  });
  useEffect(() => {
    if (auth.status !== "authenticated" || !access || !access.all_data && !access.features.includes("overview")) return;
    const abort = new AbortController();
    const client = createOverviewClient(window.location.origin);
    void client.get({ wallet_after: walletAfter }, { signal: abort.signal }).then(value => {
      if (abort.signal.aborted) return;
      if (value.authority_revision !== access.user.revision || !access.all_data && (
        value.admin !== null || value.pricing_review !== null ||
        value.accounts !== null && (!access.features.includes("accounts") || value.accounts.some(({ account }) => !access.account_ids.includes(account.id))) ||
        value.wallets !== null && (!access.features.includes("balances") || value.wallets.rows.some(row => !access.participant_ids.includes(row.id))) ||
        value.dispatch !== null && !access.features.includes("dispatch"))) {
        void refreshSession();
        return;
      }
      if (value.wallets?.rows.some(row => row.id === walletAfter)) throw new Error("Invalid wallet continuation");
      setState({ owner, data: value, error: null });
    }).catch(error => {
      if (abort.signal.aborted) return;
      const failure = connectionFailure(error);
      setState({ owner, data: null, error: failure.status === 0 ? requestFailureText(failure.text, "概览待核对。") : failure.text });
      if ([401, 403, 404].includes(failure.status)) void refreshSession();
    });
    return () => abort.abort();
  }, [auth.status, access, owner, walletAfter, refreshSession]);
  const current = state.owner === owner && auth.status === "authenticated";
  return { data: current ? state.data : null, error: current ? state.error : null, reload };
}
