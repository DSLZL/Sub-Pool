"use client";

import { createConnectionClient } from "@sub-pool/contracts/client";
import type { ConnectionConfiguration, ConnectionWriteGrants } from "@sub-pool/contracts/connection";
import { createContext, useCallback, useContext, useEffect, useState } from "react";
import { connectionFailure, sourceWriteAvailability } from "./connection-data";
import { useApp, useFocusRefresh } from "./store";

export const UpstreamWriteReloadContext = createContext<(() => void) | null>(null);

export function useUpstreamWriteReload() {
  const reload = useContext(UpstreamWriteReloadContext);
  if (!reload) throw new Error("UpstreamWriteReloadContext is required");
  return reload;
}

export function useUpstreamWriteAvailability() {
  const { auth, isAdmin, refreshSession, readLocal, invalidateLocal } = useApp();
  const allowed = auth.status === "authenticated" && isAdmin;
  const [refresh, setRefresh] = useState(0);
  const key = `${auth.epoch}:${auth.access?.user.revision ?? ""}:${refresh}`;
  const [snapshot, setSnapshot] = useState<{ key: string; configuration: ConnectionConfiguration; grants: ConnectionWriteGrants } | null>(null);
  const reload = useCallback(() => {
    invalidateLocal("connection");
    invalidateLocal("write-grants");
    setRefresh(value => value + 1);
  }, [invalidateLocal]);
  useFocusRefresh(() => { if (allowed) setRefresh(value => value + 1); });

  useEffect(() => {
    if (!allowed) return;
    const abort = new AbortController();
    const client = createConnectionClient(window.location.origin);
    void Promise.all([
      readLocal("connection", signal => client.get({}, { signal })),
      readLocal("write-grants", signal => client.writeGrants({}, { signal })),
    ]).then(([configuration, grants]) => {
      if (!abort.signal.aborted) setSnapshot({ key, configuration, grants });
    }).catch(error => {
      if (abort.signal.aborted) return;
      const { status } = connectionFailure(error);
      if (status === 401 || status === 403) void refreshSession();
    });
    return () => abort.abort();
  }, [allowed, key, readLocal, refreshSession]);

  const current = allowed && snapshot?.key === key ? snapshot : null;
  const status = (capability: "pricing" | "scheduling") => {
    if (!allowed) return "closed";
    return sourceWriteAvailability(current?.configuration ?? null, current?.grants ?? null, capability);
  };
  return { pricing: status("pricing"), scheduling: status("scheduling"), reload };
}
