"use client";

import { glossary, uiCopy } from "@/lib/glossary";
import { useMemo, useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { ArrowRight, Activity, Check } from "lucide-react";
import { Badge, Card, Grid, Money, Outcome, PageHeader, Stat, Val, Callout, KV, Button, Empty } from "@/components/ui";
import { AccountCard } from "@/components/quota";
import { SyncReadings } from "@/components/sync-readings";
import { bindObservation, compactTime, jobNote, type AccountRow } from "@/lib/accounts-data";
import { displayTime } from "@/lib/connection-data";
import { useApp } from "@/lib/store";
import { useRecordedUsage } from "@/lib/use-recorded-usage";
import { CursorNavigation } from "@/components/cursor-navigation";
import { firstUseSteps } from "@/lib/overview-data";
import { dispatchSummaryText } from "@/lib/dispatch-control-data";
import { useOverview } from "@/lib/use-overview";
import { Operations } from "./operations";

export default function Overview() {
  const { auth, isAdmin, displayTimezone, settingsRevision, settingsSavedAt, refreshSettings } = useApp();
  const router = useRouter();
  const [walletPage, setWalletPage] = useState({ epoch: -1, after: "" });
  const walletAfter = walletPage.epoch === auth.epoch ? walletPage.after : "";
  const { data, error, reload } = useOverview(walletAfter);
  const rows = useMemo(() => data?.accounts?.map(({ account, observation }): AccountRow => {
    try { return { account, observation: bindObservation(account, observation), error: null }; }
    catch { return { account, observation: null, error: "观测待核对。" }; }
  }) ?? [], [data?.accounts]);
  const accounts = useMemo(() => rows.map(({ account }) => ({ ...account, localName: account.name })), [rows]);
  const accountCatalogAvailable = data?.accounts != null;
  const accountsAllowed = isAdmin || !!auth.access?.features.includes("accounts");
  const accountCatalogError = data && accountsAllowed && !accountCatalogAvailable ? "账号待核对。" : null;
  const recorded = useRecordedUsage({ accounts, accountCatalogAvailable, accountCatalogError }, undefined, undefined, { totalsOnly: true });
  const wallets = data?.wallets;
  const walletsAllowed = isAdmin || !!auth.access?.features.includes("balances");
  const walletError = data && walletsAllowed && !wallets ? "余额待核对。" : null;
  const dispatch = data?.dispatch;
  const dispatchAllowed = isAdmin || !!auth.access?.features.includes("dispatch");
  const dispatchText = dispatch ? dispatchSummaryText(dispatch.control, dispatch.pending, dispatch.review) : "调度待核对。";
  const admin = data?.admin;
  const reviewCount = dispatch && (!isAdmin || data?.pricing_review != null && data.wallet_review != null)
    ? dispatch.review + (data?.pricing_review ?? 0) + (data?.wallet_review ?? 0) : null;
  const setup = isAdmin ? firstUseSteps({
    timezoneSaved: settingsRevision === null ? null : settingsSavedAt !== null,
    connection: admin?.connection ?? null,
    catalog: accountCatalogAvailable ? { revision: data?.connection_revision ?? null, accounts } : null,
    policy: admin?.policy ?? null,
    participantReady: admin?.participant_ready ?? null,
    poolReady: admin?.pool_ready ?? null,
  }) : [];
  const setupError = isAdmin && displayTimezone === null ? "时区待核对。" : null;
  const setupFailed = !!(setupError ?? error ?? accountCatalogError);
  const showSetup = setup.some(step => step.done === false || (setupFailed && step.done === null));
  const readerWithoutAccounts = !isAdmin && (accountCatalogAvailable && accounts.length === 0
    || auth.status === "authenticated" && !!auth.access && !auth.access.features.includes("accounts"));
  const latestRun = admin?.latest_run;
  const observationsReady = accountCatalogAvailable;
  const recentAttempt = rows.flatMap(row => row.observation?.latest_attempt ? [row.observation.latest_attempt] : [])
    .sort((a, b) => BigInt(a.id) > BigInt(b.id) ? -1 : BigInt(a.id) < BigInt(b.id) ? 1 : 0)[0];
  const attention = rows.filter(row => row.error || row.observation?.stale_warning || ["failed", "interrupted", "conflict"].includes(row.observation?.latest_attempt?.state ?? "")
    || ["source_changed", "connection_changed", "connection_unavailable", "identity_unverified", "source_mode_changed"].includes(row.observation?.freshness ?? ""))
    .map(row => ({ tone: row.observation?.latest_attempt?.state === "failed" ? "bad" as const : "warn" as const,
      text: `${row.account.name}：${row.error ?? (row.observation?.latest_attempt && row.observation.latest_attempt.state !== "succeeded" ? jobNote(row.observation.latest_attempt) : "数据待核对")}`,
      href: `/console/accounts?id=${row.account.id}` }));
  const time = (value: string | null | undefined) => displayTime(value, displayTimezone, false);
  const problem = error ?? accountCatalogError ?? walletError ?? setupError;

  return (
    <>
      <PageHeader
        title="概览"
        desc={data ? `读取于 ${time(data.checked_at)}` : uiCopy.loading} helpTopic="authority"
        actions={
          <>
            {problem && <Button onClick={() => {
              reload();
              if (isAdmin) void refreshSettings();
            }}>{uiCopy.reload}</Button>}
            {isAdmin && data?.connection_revision && (accounts.length > 0 || !!wallets?.rows.length) &&
              <SyncReadings key={auth.epoch + ":" + data.connection_revision} accounts={accounts} revision={data.connection_revision} wallets={wallets?.rows} reload={reload} />}
            {isAdmin && <Button onClick={() => router.push("/console/accounts")} icon={<Activity size={14} />}>采集状态</Button>}
          </>
        }
      />
      {problem && <Callout tone="unk">{problem}</Callout>}
      <Grid cols={4}>
        <Stat label={isAdmin ? "纳管账号" : "可见账号"} value={accountCatalogAvailable ? accounts.length : <Val v={null} />} sub={observationsReady ? `${rows.filter(row => row.observation?.freshness === "fresh").length} 个数据新鲜` : "观测不齐"} />
        <Stat
          label={isAdmin ? "批次时间" : "最近尝试"}
          value={<span className="text-[18px]">{isAdmin ? latestRun ? compactTime(latestRun.created_at, displayTimezone) : uiCopy.noRecords : recentAttempt ? <Outcome k={recentAttempt.state} /> : uiCopy.noRecords}</span>}
          sub={<span>{isAdmin ? latestRun ? <>成功 {latestRun.counts.succeeded} · <span className="text-bad">失败 {latestRun.counts.failed}</span> · 跳过 {latestRun.counts.skipped} · 冲突 {latestRun.counts.conflict} · 中断 {latestRun.counts.interrupted} · 排队 {latestRun.counts.queued} · 执行 {latestRun.counts.running}</> : "暂无结果" : recentAttempt ? time(recentAttempt.finished_at ?? recentAttempt.started_at ?? recentAttempt.queued_at) : "授权账号"}</span>}
        />
        <Stat label={isAdmin ? "未归属费用" : "成员费用"} value={<Money v={isAdmin ? recorded.data?.view?.unassigned?.metrics.total_cost : recorded.data?.view?.summary.metrics.total_cost} prefix="$" />} sub={recorded.data?.view ? `${time(recorded.data.view.start_at)} 至 ${time(recorded.data.view.end_at)}${recorded.data.missingAccounts.length ? `；另有 ${recorded.data.missingAccounts.length} 个账号待采集` : ""}` : recorded.error ?? (recorded.ready ? "暂无费用" : `读取中${glossary.recordedConsumption}`)} />
        <Stat label={uiCopy.pendingReview} value={<Val v={reviewCount} digits={0} />} tone={reviewCount === 0 ? undefined : "unk"} sub={reviewCount === null ? uiCopy.loading : reviewCount ? <>{isAdmin && <><Link href="/console/pricing" className="text-brand hover:underline">核对计价</Link> · <Link href="/console/balances" className="text-brand hover:underline">核对钱包</Link> · </>}<Link href="/console/dispatch" className="text-brand hover:underline">核对暂停</Link></> : uiCopy.noRecords} />
      </Grid>

      {isAdmin && data && <Operations key={auth.epoch} initial={data.operations} accounts={accounts} revision={data.connection_revision} time={time} reload={reload}/>}
      {attention.length > 0 && (
        <Card title="需要关注" className="mt-4" pad={false}>
          <ul className="divide-y divide-line">
            {attention.map((a, i) => (
              <li key={i}>
                <Link href={a.href} className="flex items-center gap-3 px-4 py-2.5 text-[13px] hover:bg-surface-2/60">
                  <span className={`h-2 w-2 shrink-0 rounded-full ${{ bad: "bg-bad", warn: "bg-warn", unk: "bg-unk" }[a.tone]}`} />
                  <span className="flex-1">{a.text}</span>
                  <ArrowRight size={14} className="text-faint" />
                </Link>
              </li>
            ))}
          </ul>
        </Card>
      )}

      <div className="mt-6 mb-3 flex items-center justify-between">
        <h2 className="text-[15px] font-semibold">额度窗口</h2>
        <Link href="/console/accounts" className="text-[12.5px] text-brand hover:underline">查看全部</Link>
      </div>
      {showSetup && (
        <Card title="开始使用" className="mb-4">
          <ol className="divide-y divide-line">
            {setup.map(step => (
              <li key={step.label} className="flex flex-wrap items-center justify-between gap-2 py-2 text-[13px]">
                <span className="font-medium">{step.label}</span>
                <div className="flex flex-wrap items-center gap-2">
                  <Badge tone={step.done ? "ok" : step.done === null ? "unk" : "muted"}>
                    {step.done && <Check size={12} aria-hidden />}
                    {step.done ? "已完成" : step.done === null ? uiCopy.pendingReview : "待完成"}
                  </Badge>
                  {!step.done && step.href && <Link href={step.href} className="text-[12.5px] text-brand hover:underline">{step.entry}</Link>}
                </div>
              </li>
            ))}
          </ol>
        </Card>
      )}
      {!showSetup && !readerWithoutAccounts && !observationsReady && <Empty title={problem ? "账号不可用" : uiCopy.loading} />}
      {!showSetup && (readerWithoutAccounts || observationsReady && rows.length === 0) &&
        <Empty title={uiCopy.noAccounts}>{!isAdmin && "联系管理员。"}</Empty>}
      <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-4">
        {rows.map(row => <AccountCard key={row.account.id} a={row} onClick={() => router.push(`/console/accounts?id=${row.account.id}`)} />)}
      </div>

      <Grid cols={isAdmin ? 3 : 2} className="mt-6">
        <Card
          title={isAdmin ? "参与者余额" : "我的余额"}
          desc={!walletsAllowed ? "无钱包权限。" : walletError ?? (wallets ? "确认读数" : "读取余额…")}
          className={isAdmin ? "self-start lg:col-span-2" : ""}
          pad={false}
          actions={<Link href="/console/balances" className="text-[12.5px] text-brand hover:underline">余额建议</Link>}
        >
          <div className="overflow-x-auto">
            <table className="w-full text-[13px]">
              <thead>
                <tr className="border-b border-line text-left text-[12px] text-muted">
                  <th className="px-4 py-2 font-medium">{uiCopy.participant}</th>
                  <th className="px-4 py-2 text-right font-medium">余额</th>
                  <th className="px-4 py-2 text-right font-medium">冻结</th>
                  <th className="px-4 py-2 font-medium">最近应用</th>
                </tr>
              </thead>
              <tbody>
                {wallets?.rows.filter(p => p.enabled).map(p => (
                  <tr key={p.id} className="border-b border-line last:border-0">
                    <td className="px-4 py-2.5">{p.name}</td>
                    <td className="px-4 py-2.5 text-right" title={`${time(p.read_at)} · ${p.confirmed_id ? `最近确认 #${p.confirmed_id}。` : "无确认读数。"}${p.latest_id ? `尝试 #${p.latest_id} · ${time(p.attempted_at)}${p.latest_available ? "" : " · 未取得读数"}。` : "暂无读数。"}${p.references_current ? "" : "读数待核对。"}`}><Val v={p.balance} /></td>
                    <td className="px-4 py-2.5 text-right text-muted" title={time(p.read_at)}><Val v={p.frozen} /></td>
                    <td className="px-4 py-2.5"><span className="text-faint">{p.application_state ? <Outcome k={p.application_state === "applied" ? "confirmed" : p.application_state} /> : "暂无请求"}</span></td>
                  </tr>
                ))}
                {!wallets?.rows.some(p => p.enabled) && <tr className="border-b border-line last:border-0"><td className="px-4 py-2.5" colSpan={4}>{walletError ?? (!walletsAllowed ? "无钱包权限。" : wallets ? "暂无参与者。" : "暂无读数。")}</td></tr>}
              </tbody>
            </table>
          </div>
          <CursorNavigation after={walletAfter} next={wallets?.next_after ?? null} onChange={after => setWalletPage({ epoch: auth.epoch, after })} />
        </Card>

        {isAdmin ? (
          <div className="space-y-4">
            <Card title="系统健康" desc={`查询于 ${time(data?.checked_at)}`}>
              <KV cols={1} items={[
                ["应用进程", <Badge key="a" tone={data ? "ok" : "unk"} dot>{data ? "查询正常" : "未确认"}</Badge>],
                ["采集任务", <Badge key="c" tone={admin?.worker_recent ? "info" : "unk"} dot>{admin ? `${admin.worker_recent ? "任务活跃" : "任务待核对"} · 定时${admin.policy.enabled ? "启用" : "关闭"}` : "未读取"}</Badge>],
                ["调度控制", <Badge key="d" tone="unk" dot className="max-w-full whitespace-normal!">{dispatchText}</Badge>],
                ["心跳记录", time(admin?.worker_seen_at)],
              ]} />
            </Card>
          </div>
        ) : (
          <Card title="说明">
            <Callout tone="info">{dispatchAllowed ? dispatchText : "无调度权限。"}</Callout>
          </Card>
        )}
      </Grid>
    </>
  );
}
