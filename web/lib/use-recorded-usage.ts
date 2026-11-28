"use client";

import { glossary, uiCopy } from "@/lib/glossary";
import { useCallback, useEffect, useMemo, useState } from "react";
import { requestFailureText } from "./request-id";
import { createParticipantsClient } from "@sub-pool/contracts/client";
import { connectionFailure } from "@/lib/connection-data";
import { RecordedSelectionError } from "@/lib/pools-data";
import { UsageReadError, usageWindow, type UsageWindow } from "@/lib/usage-data";
import { readRecordedUsagePage, type RecordedUsagePage } from "@/lib/recorded-usage-page";
import type { useScope } from "@/lib/scope";
import { useApp } from "@/lib/store";

export type RecordedUsageQuery = UsageWindow & { participant_id: string };

export function useRecordedUsage(scope: Pick<ReturnType<typeof useScope>, "accounts" | "accountCatalogAvailable" | "accountCatalogError">,
  accountID?: string, query?: RecordedUsageQuery, { totalsOnly = false, active = true } = {}) {
  const { auth, isAdmin, refreshSession, timezone, settingsRevision, refreshSettings } = useApp();
  const allowed = active && auth.status === "authenticated" && (isAdmin || !!auth.access?.features.includes("usage"));
  const catalogAllowed = isAdmin || !!auth.access?.features.includes("accounts");
  const catalogReady = !catalogAllowed || scope.accountCatalogAvailable;
  const catalog = useMemo(() => catalogAllowed ? scope.accounts : (auth.access?.account_ids ?? []).map(id => ({ id })),
    [catalogAllowed, scope.accounts, auth.access?.account_ids]);
  const authorityRevision = auth.access?.user.revision ?? "";
  const owner = `${auth.epoch}:${authorityRevision}:${settingsRevision}:${timezone}`;
  const [refresh, setRefresh] = useState(0);
  const reload = useCallback(() => setRefresh(value => value + 1), []);
  const [state, setState] = useState<{ owner: string; accountID?: string; query?: RecordedUsageQuery; refresh: number; accounts: typeof catalog; data: RecordedUsagePage | null; window: UsageWindow | null; ready: boolean; error: string | null }>({ owner: "", accounts: [], refresh: -1, data: null, window: null, ready: false, error: null });
  useEffect(() => {
    let alive = true;
    const abort = new AbortController();
    const base = { owner, accountID, query, refresh, accounts: catalog };
    setState({ ...base, data: null, window: null, ready: false, error: null });
    if (!allowed || !catalogReady || !timezone || !settingsRevision) return () => { alive = false; abort.abort(); };
    void (async () => {
      try {
        if (accountID !== undefined && !catalog.some(account => account.id === accountID)) throw new RecordedSelectionError(uiCopy.chooseAccount);
        const client = createParticipantsClient(window.location.origin), signal = abort.signal;
        const accounts = accountID === undefined ? catalog : catalog.filter(account => account.id === accountID);
        const period = query ?? usageWindow(14, new Date(), timezone);
        const data = await readRecordedUsagePage(client.recorded, accounts, { start_at: period.start_at, end_at: period.end_at },
          { timezone, revision: settingsRevision, authority: authorityRevision }, query?.participant_id ?? "", null, signal,
          { limit: 0, breakdown: totalsOnly ? undefined : "summary", fallbackLatest: !query });
        if (alive) setState({ ...base, data, window: period, ready: true, error: null });
      } catch (error) {
        if (!alive) return;
        const failure = connectionFailure(error);
        setState({ ...base, data: null, window: null, ready: false, error: error instanceof RecordedSelectionError ? error.message : failure.status === 0 ? requestFailureText(failure.text, `暂时无法确认${glossary.recordedConsumption}，请重读。`) : failure.text });
        if (error instanceof UsageReadError || [401, 403, 404].includes(failure.status)) void refreshSession();
        if (error instanceof UsageReadError) void refreshSettings();
      }
    })();
    return () => { alive = false; abort.abort(); };
  }, [allowed, owner, authorityRevision, accountID, query, refresh, catalog, catalogReady, totalsOnly, timezone, settingsRevision, refreshSession, refreshSettings]);
  const current = allowed && catalogReady && state.owner === owner && state.accountID === accountID && state.query === query && state.refresh === refresh && state.accounts === catalog;
  return { data: current ? state.data : null, window: current ? state.window : null, ready: current && state.ready, reload,
    error: !allowed ? "无消费权限。" : (!timezone || !settingsRevision) ? "时区待核对。" : (catalogAllowed && scope.accountCatalogError) || (current ? state.error : null) };
}
