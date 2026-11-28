"use client";

import { glossary, uiCopy } from "@/lib/glossary";
import { useEffect, useState } from "react";
import { createAccountsClient, createConnectionClient, createParticipantsClient, createPoolsClient } from "@sub-pool/contracts/client";
import { participantCreateInput, participantUpdateInput, usageHistoryRange, type Participant, type ParticipantExit } from "@sub-pool/contracts/participants";
import { poolCreateInput, poolMemberLimit, poolUpdateInput, type PoolContract } from "@sub-pool/contracts/pools";
import type { ManagedAccount } from "@sub-pool/contracts/accounts";
import type { ConnectionConfiguration } from "@sub-pool/contracts/connection";
import { connectionFailure, displayTime, readManagedPages } from "@/lib/connection-data";
import { checkParticipantExit, checkParticipantDeletion, checkParticipantSave, checkPoolSave } from "@/lib/pools-data";
import { requestFailureText } from "@/lib/request-id";
import { useApp } from "@/lib/store";
import { useScope } from "@/lib/scope";
import { useGuardedMutation } from "@/lib/use-guarded-mutation";
import { usePoolData } from "@/lib/use-pool-data";
import { useParticipantPage } from "@/lib/use-participant-page";
import { useRecordedUsage, type RecordedUsageQuery } from "@/lib/use-recorded-usage";

type MemberForm = { original: Participant | null; name: string; contact: string; notes: string; upstreamID: string; enabled: boolean; sourceID: string; connectionRevision: string };
type PoolForm = { original: PoolContract | null; name: string; enabled: boolean; accountIDs: string[] };
type NativeUser = NonNullable<Participant["binding"]["identity"]>;
const emptyUsageDraft = { accountID: "", participantID: "", startAt: "", endAt: "" };
const missingConnection = "请先配置连接。";

export function usePoolsConsole() {
  const { auth, toast, refreshSession, displayTimezone, invalidateLocal } = useApp();
  const scope = useScope(true, false);
  const { isAdmin } = scope;
  const [tab, setTab] = useState("pools");
  const participantPage = useParticipantPage(tab === "members" || tab === "spend", tab === "members");
  const members = participantPage.participants;
  const [usageDraft, setUsageDraft] = useState(emptyUsageDraft);
  const [usageQuery, setUsageQuery] = useState<{ accountID: string; window: RecordedUsageQuery; member: Participant | null } | null>(null);
  const [usageMember, setUsageMember] = useState<Participant | null>(null);
  const [usageError, setUsageError] = useState<string | null>(null);
  const poolData = usePoolData(tab === "history", { paged: true, withCurrent: tab === "pools", active: tab === "pools" || tab === "history" });
  const recorded = useRecordedUsage(scope, usageQuery?.accountID || undefined, usageQuery?.window, { active: tab === "spend" });
  const [weeklyPool, setWeeklyPool] = useState<{ id: string; name: string; epoch: number } | null>(null);
  const [poolForm, setPoolForm] = useState<PoolForm | null>(null);
  const sharePage = useParticipantPage(!!poolForm);
  const editPool = poolForm?.original ?? null;
  const [editMembers, setEditMembers] = useState<Participant[]>([]);
  const [editAccounts, setEditAccounts] = useState<ManagedAccount[]>([]);
  const [editConfig, setEditConfig] = useState<ConnectionConfiguration | null>(null);
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [editMember, setEditMember] = useState<MemberForm | null>(null);
  const [userQ, setUserQ] = useState("");
  const [candidatePage, setCandidatePage] = useState(1);
  const [candidateNext, setCandidateNext] = useState<number | null>(null);
  const [upstreamUsers, setUpstreamUsers] = useState<NativeUser[]>([]);
  const [bindingOwners, setBindingOwners] = useState<Record<string, { id: string; name: string }>>({});
  const [selectedNative, setSelectedNative] = useState<NativeUser | null>(null);
  const [candidateError, setCandidateError] = useState<string | null>(null);
  const [candidatesReady, setCandidatesReady] = useState(false);
  const [exitTarget, setExitTarget] = useState<Participant | null>(null);
  const [exitAttempt, setExitAttempt] = useState<{ target: Participant; acknowledgement: ParticipantExit | null } | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<Participant | null>(null);
  const [deleteAttempt, setDeleteAttempt] = useState<Participant | null>(null);
  const [stale, setStale] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const { activate, run, isBusy, setBlocked, blocked, pending: operation } = useGuardedMutation();
  useEffect(activate, [activate]);
  const opening = operation === "open";
  const pending = operation === "submit";
  const time = (value: string | null | undefined) => displayTime(value, displayTimezone, false);

  const reload = async () => {
    if (isBusy()) return;
    if (deleteAttempt) { setDeleteTarget(deleteAttempt); return; }
    if (exitAttempt) { setExitTarget(exitAttempt.target); return; }
    recorded.reload();
    participantPage.reload();
    await Promise.all([poolData.reload(), scope.reloadAccounts()]);
  };

  const fail = (cause: unknown, confirmed: string | null = null, dispatched = false) => {
    const failure = connectionFailure(cause);
    let text = failure.text;
    if (confirmed) text = requestFailureText(failure.text, `${confirmed}。请重读。`);
    else if (!dispatched && failure.status === 0) text = requestFailureText(failure.text, uiCopy.readFailed);
    setError(text);
    setNotice(text);
    if (confirmed || dispatched && failure.status === 0) setBlocked(true);
    if ([404, 409].includes(failure.status)) setStale(true);
    if ([401, 403].includes(failure.status)) {
      setEditMember(null);
      setPoolForm(null);
      setExitTarget(null);
      setDeleteTarget(null);
      setDeleteAttempt(null);
      void refreshSession();
    }
  };

  const openEditor = <T,>(read: (signal: AbortSignal) => Promise<T>, apply: (value: T) => void) =>
    run({
      name: "open",
      action(signal) {
        setError(null);
        setStale(false);
        return read(signal);
      },
      apply,
      onFailure: fail,
    });

  const openPool = (pool: PoolContract | null = null) => {
    if (!isAdmin) return;
    return openEditor(async signal => {
      const [value, config] = await Promise.all([
        pool ? createPoolsClient(window.location.origin).get({ id: pool.pool_id }, { signal }) : Promise.resolve(null),
        createConnectionClient(window.location.origin).get({}, { signal }),
      ]);
      signal.throwIfAborted();
      if (!config.source_id || !config.credential_set) return null;
      const accounts = await readManagedPages(after => createAccountsClient(window.location.origin).list({ after, search: "", limit: 100 }, { signal }), config.revision);
      const client = createParticipantsClient(window.location.origin), participants: Participant[] = [];
      const selected = value?.participants ?? [];
      for (let offset = 0; offset < selected.length; offset += 4) {
        const batch = await Promise.allSettled(selected.slice(offset, offset + 4).map(item => client.get({ id: item.id }, { signal })));
        for (const result of batch) {
          signal.throwIfAborted();
          if (result.status === "fulfilled") participants.push(result.value);
          else if (connectionFailure(result.reason).status !== 404) throw result.reason;
        }
      }
      return { value, config, accounts, participants };
    }, current => {
      if (!current) { setNotice(missingConnection); return; }
      const { value, config, accounts, participants } = current;
      setPoolForm({ original: value, name: value?.name ?? "", enabled: value?.enabled ?? true, accountIDs: value?.accounts.map(account => account.id) ?? [] });
      setEditConfig(config);
      setEditAccounts(accounts);
      setEditMembers(participants);
      sharePage.changeSearch("");
      setDraft(Object.fromEntries((value?.participants ?? []).map(member => [member.id, member.share_percent])));
    });
  };

  const openMember = (member: Participant | null = null) => {
    if (!isAdmin || !participantPage.ready) return;
    return openEditor(async signal => {
      setUserQ("");
      setCandidatePage(1);
      setSelectedNative(null);
      const [config, value] = await Promise.all([
        createConnectionClient(window.location.origin).get({}, { signal }),
        member ? createParticipantsClient(window.location.origin).get({ id: member.id }, { signal }) : Promise.resolve(null),
      ]);
      if (!config.source_id || !config.credential_set) return null;
      return {
        original: value, name: value?.name ?? "", contact: value?.contact ?? "", notes: value?.notes ?? "", enabled: value?.enabled ?? true,
        upstreamID: value?.source_current ? value.binding.upstream_user_id : "", sourceID: config.source_id, connectionRevision: config.revision,
      };
    }, form => { if (form) setEditMember(form); else setNotice(missingConnection); });
  };

  const candidateSource = editMember?.sourceID, candidateRevision = editMember?.connectionRevision;
  useEffect(() => {
    const abort = new AbortController();
    const { signal } = abort;
    setUpstreamUsers([]);
    setBindingOwners({});
    setCandidateError(null);
    setCandidatesReady(false);
    setCandidateNext(null);
    if (!isAdmin || !candidateSource || !candidateRevision || pending) return;
    if ([...userQ].length > 100 || new TextEncoder().encode(userQ).length > 256) {
      setCandidateError("缩短搜索内容。");
      return;
    }
    void createParticipantsClient(window.location.origin).candidates({ source_id: candidateSource, revision: candidateRevision, page: candidatePage, search: userQ, include_binding_owners: true }, { signal }).then(value => {
      if (signal.aborted) return;
      if (value.source_id !== candidateSource || value.connection_revision !== candidateRevision || value.page !== candidatePage ||
        !value.binding_owners || value.next_page !== null && value.next_page !== candidatePage + 1) throw new Error("Candidate page changed");
      setUpstreamUsers(value.users);
      setBindingOwners(value.binding_owners);
      setCandidateNext(value.next_page);
      setCandidatesReady(value.read.state === "available");
      if (value.read.state !== "available") setCandidateError(`用户读取失败（${value.read.state} / ${value.read.reason}）。`);
    }).catch(cause => {
      if (signal.aborted) return;
      const failure = connectionFailure(cause);
      setCandidateError(failure.status === 0 ? requestFailureText(failure.text, "候选读取不齐。") : failure.text);
      if ([401, 403].includes(failure.status)) { setEditMember(null); void refreshSession(); }
    });
    return () => abort.abort();
  }, [isAdmin, candidateSource, candidateRevision, candidatePage, userQ, pending, refreshSession]);

  const changeShare = (id: string, value: string) => {
    const member = sharePage.participants.find(item => item.id === id);
    if (member) setEditMembers(items => [...items.filter(item => item.id !== id), member]);
    setDraft(items => ({ ...items, [id]: value }));
  };

  const saveShares = async () => {
    if (!isAdmin || !poolForm || !editConfig?.source_id || blocked || stale || isBusy()) return;
    const fields = { name: poolForm.name, enabled: poolForm.enabled, source_id: editConfig.source_id, connection_revision: editConfig.revision,
      accounts: poolForm.accountIDs.map(id => ({ id, revision: editAccounts.find(account => account.id === id)?.revision })),
      participants: Object.entries(draft).filter(([, value]) => value !== "").map(([id, share_percent]) => ({ id, share_percent, revision: editMembers.find(member => member.id === id)?.revision })),
    };
    const input = editPool
      ? { kind: "update" as const, ...poolUpdateInput.safeParse({ ...fields, id: editPool.pool_id, revision: editPool.revision }) }
      : { kind: "create" as const, ...poolCreateInput.safeParse(fields) };
    if (!input.success) {
      setError(fields.participants.length > poolMemberLimit ? "合同最多 10,000 人。" : "核对份额。");
      return;
    }
    let confirmed: string | null = null;
    await run({
      name: "submit",
      async action(signal) {
        setError(null);
        const client = createPoolsClient(window.location.origin);
        const value = input.kind === "update" ? await client.update(input.data, { signal }) : await client.create(input.data, { signal });
        signal.throwIfAborted();
        checkPoolSave(value, input.data);
        confirmed = `合同 v${value.revision} 已保存`;
        const saved = await client.contract({ id: value.id }, { signal });
        checkPoolSave(saved, input.data, value);
        return { saved, title: confirmed };
      },
      apply({ saved, title }) {
        setPoolForm(null);
        setNotice(null);
        toast({ tone: "ok", title, body: `实际生效 ${saved.effective_at}` });
        void poolData.reload();
      },
      onFailure: cause => fail(cause, confirmed, true),
    });
  };

  const saveMember = async () => {
    if (!isAdmin || !editMember || blocked || stale || isBusy()) return;
    const fields = { source_id: editMember.sourceID, connection_revision: editMember.connectionRevision, upstream_id: editMember.upstreamID, name: editMember.name, contact: editMember.contact, notes: editMember.notes, enabled: editMember.enabled };
    if (!participantCreateInput.safeParse(fields).success) { setError(`核对名称和 ${glossary.sub2api} 用户。`); return; }
    const original = editMember.original;
    let confirmed: string | null = null;
    await run({
      name: "submit",
      async action(signal) {
        setError(null);
        const client = createParticipantsClient(window.location.origin);
        const result = original ? await client.update(participantUpdateInput.parse({ ...fields, id: original.id, revision: original.revision }), { signal }) : await client.create(fields, { signal });
        signal.throwIfAborted();
        if (!result.participant) return result;
        checkParticipantSave(result.participant, fields, original);
        confirmed = "参与者已保存";
        const saved = await client.get({ id: result.participant.id }, { signal });
        checkParticipantSave(saved, fields, original, result.participant);
        return { ...result, participant: saved };
      },
      apply({ participant, read }) {
        if (!participant) { setError(`读取失败（${read?.state} / ${read?.reason}），未保存参与者。`); return; }
        setEditMember(null);
        setNotice(null);
        toast({ tone: "ok", title: "参与者已保存", body: "已保存参与者。" });
        invalidateLocal("participants");
        participantPage.reload();
        void poolData.reload();
      },
      onFailure: cause => fail(cause, confirmed, true),
    });
  };

  const openExit = (member: Participant) => {
    if (!isAdmin || isBusy()) return;
    if (exitAttempt) { setExitTarget(exitAttempt.target); return; }
    return openEditor(signal => createParticipantsClient(window.location.origin).get({ id: member.id }, { signal }), setExitTarget);
  };

  const exitMember = async () => {
    if (!isAdmin || !exitTarget || stale && !exitAttempt) return false;
    const recovering = exitAttempt !== null;
    const target = exitAttempt?.target ?? exitTarget;
    let acknowledgement = exitAttempt?.acknowledgement ?? null;
    await run({
      name: "submit",
      recoveryRead: recovering,
      async action(signal) {
        setError(null);
        setExitAttempt({ target, acknowledgement });
        const client = createParticipantsClient(window.location.origin);
        if (!recovering) {
          const value = await client.exit({ id: target.id, revision: target.revision, confirmation: target.name }, { signal });
          signal.throwIfAborted();
          checkParticipantExit(value, target);
          acknowledgement = value;
          setExitAttempt({ target, acknowledgement });
        }
        const receipt = await client.exitResult({ id: target.id, revision: target.revision }, { signal });
        checkParticipantExit(receipt, target, acknowledgement);
        return receipt;
      },
      apply(receipt) {
        setExitAttempt(null);
        setExitTarget(null);
        setBlocked(false);
        setNotice(null);
        toast({ tone: "ok", title: "退出已确认", body: `生效 ${receipt.effective_at}；${receipt.pool_contract_ids.length} 个池已保存。` });
        invalidateLocal("participants");
        participantPage.reload();
        void poolData.reload();
      },
      onFailure(cause) {
        const failure = connectionFailure(cause);
        if ([401, 403].includes(failure.status) || !recovering && !acknowledgement && [400, 404, 409, 429].includes(failure.status)) {
          setExitAttempt(null);
          fail(cause);
          return;
        }
        const text = `退出待核对。${failure.text}核对退出记录。`;
        setBlocked(true);
        setError(text);
        setNotice(text);
      },
    });
    return false;
  };

  const openDelete = (member: Participant) => {
    if (!isAdmin || isBusy()) return;
    if (deleteAttempt) { setDeleteTarget(deleteAttempt); return; }
    return openEditor(signal => createParticipantsClient(window.location.origin).get({ id: member.id }, { signal }), setDeleteTarget);
  };

  const deleteMember = async () => {
    if (!isAdmin || !deleteTarget || stale && !deleteAttempt) return false;
    const recovering = deleteAttempt !== null;
    const target = deleteAttempt ?? deleteTarget;
    let acknowledged = recovering;
    await run({
      name: "submit",
      recoveryRead: recovering,
      async action(signal) {
        setError(null);
        setDeleteAttempt(target);
        const client = createParticipantsClient(window.location.origin);
        if (!recovering) {
          await client.delete({ id: target.id, revision: target.revision, confirmation: target.name }, { signal });
          signal.throwIfAborted();
          acknowledged = true;
        }
        const receipt = await client.deleteResult({ id: target.id, revision: target.revision }, { signal });
        checkParticipantDeletion(receipt, target);
        return receipt;
      },
      apply(receipt) {
        setDeleteAttempt(null);
        setDeleteTarget(null);
        setBlocked(false);
        setNotice(null);
        toast({ tone: "ok", title: "删除已确认", body: `生效 ${receipt.effective_at} · 已保留审计` });
        invalidateLocal("participants");
        participantPage.reload();
        void poolData.reload();
        recorded.reload();
      },
      onFailure(cause) {
        const failure = connectionFailure(cause);
        if ([401, 403].includes(failure.status) || !acknowledged && [400, 404, 409, 429].includes(failure.status)) {
          setDeleteAttempt(null);
          fail(cause);
          return;
        }
        const text = `删除待核对。${failure.text}核对删除记录。`;
        setBlocked(true);
        setError(text);
        setNotice(text);
      },
    });
    return false;
  };

  const queryUsage = () => {
    const range = usageHistoryRange.safeParse({ start_at: usageDraft.startAt, end_at: usageDraft.endAt });
    if (!range.success) { setUsageError("UTC 最长 366 天。"); return; }
    setUsageError(null);
    setUsageQuery({ accountID: usageDraft.accountID, window: { ...range.data, participant_id: usageDraft.participantID }, member: usageMember });
  };

  const clearUsage = () => {
    setUsageQuery(null);
    setUsageDraft(emptyUsageDraft);
    setUsageMember(null);
    setUsageError(null);
  };

  return {
    tab, setTab, opening, pending, blocked, reload, openPool, openMember, time,
    problem: notice ?? poolData.error ?? participantPage.error,
    canCreatePool: poolData.ready && scope.accountCatalogAvailable,
    canCreateMember: participantPage.ready,
    weeklyPool: isAdmin && weeklyPool?.epoch === auth.epoch ? weeklyPool : null,
    closeWeeklyPool: () => setWeeklyPool(null),
    poolList: {
      poolData, isAdmin, members, pending, opening, blocked, time, openPool,
      openWeeklyPool: (pool: PoolContract) => setWeeklyPool({ id: pool.pool_id, name: pool.name, epoch: auth.epoch }),
    },
    participantList: { participantPage, isAdmin, members, pending, opening, blocked, exitAttempt, deleteAttempt, openMember, openExit, openDelete },
    spend: { scope, isAdmin, members, participantPage, recorded, usageQuery, usageDraft, usageMember, usageError,
      setUsageDraft: (draft: typeof usageDraft) => {
        if (draft.participantID !== usageDraft.participantID) setUsageMember(members.find(item => item.id === draft.participantID) ?? null);
        setUsageDraft(draft);
      }, queryUsage, clearUsage, time },
    history: poolData,
    dialogs: {
      isAdmin, pending, blocked, stale, error, poolForm, editPool, editMembers, members, editAccounts, draft, editMember,
      userQ, upstreamUsers: selectedNative && !upstreamUsers.some(user => user.upstream_id === selectedNative.upstream_id)
        ? [selectedNative, ...upstreamUsers] : upstreamUsers,
      candidatePage, candidateNext, setCandidatePage, candidateError, candidatesReady, bindingOwners, exitTarget, exitAttempt, deleteTarget, deleteAttempt,
      chooseUpstream: (user: NativeUser) => {
        setSelectedNative(user);
        setEditMember(current => current ? { ...current, upstreamID: user.upstream_id } : current);
      },
      sharePage, setPoolForm, changeShare, setEditMember, setUserQ: (value: string) => { setUserQ(value); setCandidatePage(1); }, saveShares, saveMember, exitMember, deleteMember,
      closePool: () => { if (!isBusy()) setPoolForm(null); },
      closeMember: () => { if (!isBusy()) setEditMember(null); },
      closeExit: () => { if (!isBusy()) setExitTarget(null); },
      closeDelete: () => { if (!isBusy()) setDeleteTarget(null); },
    },
  };
}

export type PoolsConsole = ReturnType<typeof usePoolsConsole>;
