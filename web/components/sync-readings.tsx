"use client";

import { useEffect, useRef, useState } from "react";
import { createMonitoringClient, createUsageClient, createWalletsClient } from "@sub-pool/contracts/client";
import type { ManagedAccount } from "@sub-pool/contracts/accounts";
import { jobNote } from "@/lib/accounts-data";
import { checkWalletRefreshReceipt, walletReadInput } from "@/lib/wallet-actions";
import { connectionFailure, displayTime } from "@/lib/connection-data";
import { useApp } from "@/lib/store";
import { Button, Field, Modal, Select } from "./ui";

type Target = { id: string; name: string };
type Props = { initialAccount?: string; accounts: ManagedAccount[]; revision: string; wallets?: Target[]; reload: () => void };
const options = (items: Target[]) => items.map(({ id, name }) => ({ value: id, label: name }));

export function SyncReadings({ initialAccount, accounts, revision, wallets = [], reload }: Props) {
  const { isAdmin, displayTimezone, refreshSession } = useApp();
  const [open, setOpen] = useState(false);
  const [accountID, setAccount] = useState(initialAccount ?? "");
  const [member, setMember] = useState("");
  const [scope, setScope] = useState("额度和用量");
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState<Record<string, string>>({});
  const request = useRef<AbortController | null>(null);
  const account = accounts.find(row => row.id === accountID);
  const wallet = wallets.find(row => row.id === member);
  useEffect(() => () => request.current?.abort(), []);
  if (!isAdmin) return null;

  async function sync() {
    if (request.current || (!account && !wallet)) return;
    const abort = new AbortController();
    request.current = abort;
    const { signal } = abort, origin = window.location.origin;
    const time = (value?: string | null) => value ? displayTime(value, displayTimezone, false) : "未知";
    setStatus({});
    setBusy(true);
    const tasks: Promise<void>[] = [];
    const run = async (label: string, work: (report: (info: string) => void) => Promise<void>) => {
      const report = (text: string) => { if (!signal.aborted) setStatus(previous => ({ ...previous, [label]: text })); };
      report("请求中");
      try { await work(report); }
      catch (error) {
        if (signal.aborted) return;
        const failure = connectionFailure(error);
        report(failure.status === 409 ? "依据已变或已有任务，请重读" : failure.text || "未确认，请重读");
        if ([401, 403].includes(failure.status)) void refreshSession();
      }
    };
    const poll = async (read: () => Promise<boolean>, report: (info: string) => void) => {
      for (let n = 0; n < 60 && !signal.aborted; n++) {
        if (document.visibilityState === "visible" && await read()) return;
        await new Promise(resolve => window.setTimeout(resolve, 2000));
      }
      report("仍待核对，请到明细查看进度");
    };

    if (account) {
      const source = { source_id: account.source_id, connection_revision: revision };
      if (scope !== "仅用量") tasks.push(run("账号额度", async report => {
        const client = createMonitoringClient(origin);
        const current = (await client.account({ id: account.id }, { signal })).latest_attempt;
        const active = current && ["queued", "running"].includes(current.state);
        const id = active ? current.run_id : (await client.collect({ ...source, all: false, account_ids: [account.id] }, { signal })).id;
        const label = (active ? "已有任务 #" : "新请求 #") + id;
        await poll(async () => {
          let after = "0";
          for (;;) {
            const result = await client.run({ id, after, limit: 100 }, { signal });
            const job = result.jobs.find(item => item.account_id === account.id);
            if (job) {
              if (job.state === "running" || job.state === "queued") {
                report(label + (job.state === "running" ? " · 执行中" : " · 已排队"));
                return false;
              }
              report(label + " · " + (job.state === "succeeded" ? "已采集 " + time(job.finished_at) : jobNote(job)) +
                (job.state !== "succeeded" && job.retry_after ? " · 可重试 " + time(job.retry_after) : ""));
              return true;
            }
            if (!result.next_after || result.next_after === after) throw new Error("missing job");
            after = result.next_after;
          }
        }, report);
      }));
      if (scope !== "仅额度") tasks.push(run("今日用量", async report => {
        const client = createUsageClient(origin);
        const midnight = Math.floor(Date.now() / 86400000) * 86400000;
        const input = { ...source, id: account.id, revision: account.revision, start_at: new Date(midnight).toISOString(), end_at: new Date(midnight + 86400000).toISOString() };
        const previous = (await client.dayStatus(input, { signal })).days[0];
        const queued = (await client.queueDays({ ...input, immediate: true }, { signal })).days[0];
        const label = previous && previous.state !== "blocked" ? "已有任务" : "新请求";
        await poll(async () => {
          const day = (await client.dayStatus(input, { signal })).days[0];
          if (!day) throw new Error("missing usage day");
          if (day.state === "waiting" || day.state === "blocked") {
            report("用量有缺口 · " + day.reason + (day.next_attempt_at ? " · 重试 " + time(day.next_attempt_at) : ""));
            return true;
          }
          if (day.state === "complete" || day.covered_through && day.covered_through !== previous?.covered_through) {
            report(label + " · " + day.records + " 条 · 已覆盖至 " + time(day.covered_through ?? day.completed_at));
            return true;
          }
          report(label + (day.state === "collecting" ? " · 采集中" : " · 等待采集") + (queued?.next_attempt_at ? " · 计划 " + time(queued.next_attempt_at) : ""));
          return false;
        }, report);
      }));
    }
    if (wallet) tasks.push(run("钱包余额", async report => {
      const client = createWalletsClient(origin);
      const input = walletReadInput(await client.get({ participant_id: wallet.id }, { signal }));
      if (input.connection_revision !== revision || input.participant_id !== wallet.id) return report("钱包绑定已变，请重读");
      const read = await client.refresh(input, { signal });
      checkWalletRefreshReceipt(input, read);
      report(read.balance.state === "reported" && read.frozen_balance.state === "reported"
        ? "已确认 " + time(read.read_at) : "读数未确认 · " + read.read.reason);
    }));
    await Promise.all(tasks);
    if (!signal.aborted) { request.current = null; setBusy(false); reload(); }
  }

  return <>
    <Button onClick={() => setOpen(true)}>{initialAccount ? "同步此账号" : "立即同步"}</Button>
    <Modal open={open} onClose={() => setOpen(false)} title="立即同步"
      footer={<Button variant="primary" disabled={busy || (!account && !wallet)} onClick={() => void sync()}>{busy ? "同步中…" : "开始同步"}</Button>}>
      <div className="space-y-3">
        <p className="text-sm text-muted">按所选目标读取上游数据。用量按 UTC 日采集，钱包余额单独核对。此操作不会提交钱包调整。</p>
        <Field label="纳管账号"><Select disabled={busy} value={accountID} onChange={e => { setStatus({}); setAccount(e.target.value); }}
          options={[{ value: "", label: "不采集账号" }, ...options(accounts)]} /></Field>
        {account && <Field label="采集范围"><Select disabled={busy} value={scope} onChange={e => { setStatus({}); setScope(e.target.value); }}
          options={["额度和用量", "仅额度", "仅用量"]} /></Field>}
        {!!wallets.length && <Field label="钱包成员"><Select disabled={busy} value={member} onChange={e => { setStatus({}); setMember(e.target.value); }}
          options={[{ value: "", label: "不读取钱包" }, ...options(wallets)]} /></Field>}
        <div role="status" className="space-y-2 text-sm">{Object.entries(status).map(([name, value]) =>
          <div key={name}><strong>{name}</strong> · {value}</div>)}</div>
      </div>
    </Modal>
  </>;
}
