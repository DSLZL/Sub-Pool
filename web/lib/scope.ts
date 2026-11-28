"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { requestFailureText } from "./request-id";
import { createAccountsClient, createParticipantsClient } from "@sub-pool/contracts/client";
import type { ManagedAccount } from "@sub-pool/contracts/accounts";
import type { Participant as RecordedParticipant } from "@sub-pool/contracts/participants";
import { useApp, useFocusRefresh } from "@/lib/store";
import { connectionFailure, readManagedPages } from "@/lib/connection-data";
import { readParticipantPages } from "@/lib/pools-data";

type Catalog = { epoch: number; accounts: (ManagedAccount & { localName: string })[]; revision: string | null; ready: boolean; error: string | null };
const noAccounts: Catalog["accounts"] = [];
const noParticipants: RecordedParticipant[] = [];

export function useScope(active = true, includeParticipants = true) {
  const { isAdmin, auth, refreshSession, readLocal } = useApp();
  const allowed = active && auth.status === "authenticated" && (isAdmin || !!auth.access?.features.includes("accounts"));
  const membersAllowed = includeParticipants && active && auth.status === "authenticated" && (isAdmin || !!auth.access?.features.includes("pools"));
  const [catalog, setCatalog] = useState<Catalog>({ epoch: -1, accounts: [], revision: null, ready: false, error: null });
  const [memberCatalog, setMemberCatalog] = useState<{ epoch: number; items: RecordedParticipant[]; ready: boolean; error: string | null }>({ epoch: -1, items: [], ready: false, error: null });
  const request = useRef({ generation: 0, alive: false });
  const memberRequest = useRef({ generation: 0, alive: false });
  const readAccounts = useCallback(async (force = false) => {
    if (!allowed || !request.current.alive) return;
    const generation = ++request.current.generation;
    const current = () => request.current.alive && request.current.generation === generation;
    setCatalog({ epoch: auth.epoch, accounts: [], revision: null, ready: false, error: null });
    try {
      const catalog = await readLocal("accounts", async signal => {
        const client = createAccountsClient(window.location.origin);
        const first = await client.list({ after: "", search: "", limit: 100 }, { signal });
        const accounts = await readManagedPages(after => after ? client.list({ after, search: "", limit: 100 }, { signal }) : Promise.resolve(first), first.connection_revision);
        return { accounts: accounts.map(account => ({ ...account, localName: account.name })), revision: first.connection_revision };
      }, force);
      if (current()) setCatalog({ epoch: auth.epoch, ...catalog, ready: true, error: null });
    } catch (error) {
      if (!current()) return;
      const failure = connectionFailure(error);
      setCatalog({ epoch: auth.epoch, accounts: [], revision: null, ready: false, error: failure.status === 0 ? requestFailureText(failure.text, "账号读取不齐。") : failure.text });
      if (failure.status === 401 || failure.status === 403) void refreshSession();
    }
  }, [allowed, auth.epoch, readLocal, refreshSession]);
  const readParticipants = useCallback(async (force = false) => {
    if (!membersAllowed || !memberRequest.current.alive) return;
    const generation = ++memberRequest.current.generation;
    const current = () => memberRequest.current.alive && memberRequest.current.generation === generation;
    setMemberCatalog({ epoch: auth.epoch, items: [], ready: false, error: null });
    try {
      const items = await readLocal("participants", signal => {
        const client = createParticipantsClient(window.location.origin);
        return readParticipantPages(after => client.list({ after, search: "", limit: 100 }, { signal }));
      }, force);
      if (current()) setMemberCatalog({ epoch: auth.epoch, items, ready: true, error: null });
    } catch (error) {
      if (!current()) return;
      const failure = connectionFailure(error);
      setMemberCatalog({ epoch: auth.epoch, items: [], ready: false, error: failure.status === 0 ? requestFailureText(failure.text, "参与者读取不全。") : failure.text });
      if ([401, 403, 404].includes(failure.status)) void refreshSession();
    }
  }, [membersAllowed, auth.epoch, readLocal, refreshSession]);
  const reloadAccounts = useCallback(() => readAccounts(true), [readAccounts]);
  const reloadParticipants = useCallback(() => readParticipants(true), [readParticipants]);
  useEffect(() => {
    request.current.alive = true;
    void readAccounts();
    return () => { request.current.alive = false; request.current.generation++; };
  }, [readAccounts]);
  useEffect(() => {
    memberRequest.current.alive = true;
    void readParticipants();
    return () => { memberRequest.current.alive = false; memberRequest.current.generation++; };
  }, [readParticipants]);
  useFocusRefresh(() => { void readAccounts(); void readParticipants(); });
  const current = allowed && catalog.epoch === auth.epoch;
  const currentMembers = membersAllowed && memberCatalog.epoch === auth.epoch;
  return {
    isAdmin, accounts: current ? catalog.accounts : noAccounts,
    connectionRevision: current ? catalog.revision : null,
    accountCatalogAvailable: current && catalog.ready,
    accountCatalogError: current ? catalog.error : allowed ? null : "无账号权限。",
    reloadAccounts,
    participantCatalog: currentMembers ? memberCatalog.items : noParticipants,
    participantCatalogAvailable: currentMembers && memberCatalog.ready,
    participantCatalogError: currentMembers ? memberCatalog.error : membersAllowed ? null : "无参与者权限。",
    reloadParticipants,
    canAccount: (id: string) => !!auth.access && (auth.access.all_data || auth.access.account_ids.includes(id)),
    canParticipant: (id: string) => !!auth.access && (auth.access.all_data || auth.access.participant_ids.includes(id)),
  };
}
