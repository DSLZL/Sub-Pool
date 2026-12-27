"use client";

import { glossary, uiCopy } from "@/lib/glossary";
import { Timestamp } from "@/components/timestamp";
import { useEffect, useRef, useState } from "react";
import { createPoolsClient } from "@sub-pool/contracts/client";
import type { WeeklyWallet, WeeklyWalletCalibrationPreview, WeeklyWalletCycleConflict, WeeklyWalletRecommendation } from "@sub-pool/contracts/pools";
import { Badge, Button, Callout, Checkbox, Input, Modal, Table } from "@/components/ui";
import { connectionFailure, weeklyWalletBlockText } from "@/lib/connection-data";
import { useApp, useVisibleRead } from "@/lib/store";
import { hasCentPrecision, moneyText } from "@/lib/money";
import { manualModes } from "@/lib/manual-issuance";

const states = {
  enabled: "已开启", paused: "待重新确认", disabled: "已关闭", unavailable: "额度池未就绪",
} as const;
const entryStates = { applied: "已确认", pending: "待确认", unknown: uiCopy.pendingReview, rejected: "未派发", failed: "失败" } as const;
const recommendationStates = {
  reclaim_ready: "可回收过期余额。",
  unavailable: "启用池并绑定。", waiting_estimate: "等待估算。",
  waiting_actual_cost: "等待实付估算。", balance_unavailable: "核对钱包读数。",
  write_unavailable: "核对写入授权。", pending: `上一笔${glossary.balanceAdjustment}待确认，请到${glossary.adjustmentRecords}核对。`,
  settled: "本周已结算。", ready: "已算出建议。",
  not_due: "本周无需发放。",
  amount_precision_unverified: "精度未核实。",
  legacy_credit_unverified: "核对旧发放。",
  cycle_conflict: "周期重叠，待核对。",
  waiting_evidence: `钱包暂停，核对 ${glossary.balanceAdjustment}。`,
  stale: "建议已失效，请重新计算。",
} as const;
const issueLabels = {
  account_unavailable: "绑定不可用", waiting_estimate: "等待估算",
  waiting_actual_cost: "核对实付费用",
  contract_changed: "核对合同", usage_unavailable: "缺少结算用量",
  usage_conflict: "用量冲突", balance_mismatch: "余额不符",
  amount_precision_unverified: "精度未核实",
  legacy_credit_unverified: "核对旧发放",
  cycle_conflict: "周期重叠，待核对",
} as const;
const referenceReasons = {
  account_unavailable: "绑定不可用", condition_changed: "核对条件",
  source_stale: "等待观测", period_unavailable: "核对周期",
  period_changed: "等待新周期", waiting_estimate: "等待首份估算",
  waiting_actual_cost: "实付费待核对", waiting_latest_estimate: "等待最新费用",
  collecting_samples: "样本不足", below_minimum_usage: "已用不足 20%",
  unstable_estimate: "波动超过 10%", ready: "已达标",
} as const;

type WeeklyWalletSubject = { id: string; name: string };
type WeeklyWalletDialogProps = (
  { mode: "settings"; pool: WeeklyWalletSubject; member?: never } |
  { mode: "settings" | "recommendation"; member: WeeklyWalletSubject; pool?: never }
) & {
  time: (value: string) => string; close: () => void; onApplied?: () => void;
};
type GroupPlan = NonNullable<WeeklyWallet["groups"]>[number]["group"];
type IssuancePlan = NonNullable<WeeklyWallet["issuances"]>[number]["issuance"];

function issuanceTerms({ contributions }: IssuancePlan) {
  return contributions.map(({ estimate_id: _estimateID, usage: _usage, ...terms }) => terms);
}

function UsageAnomalies({ usage }: { usage?: IssuancePlan["contributions"][number]["usage"] }) {
  return usage && (usage.unattributed_rows > 0 || usage.cost_issue_rows > 0)
    ? <> · 归属不明 {usage.unattributed_rows} 条 · 费用异常 {usage.cost_issue_rows} 条 · <Timestamp short value={usage.observed_at} /></> : null;
}

function CycleConflictDetails({ conflict }: { conflict: WeeklyWalletCycleConflict }) {
  const { previous, current, previous_observation: old, current_observation: latest } = conflict;
  return <div className="space-y-1 text-sm">
    <p>账本周期 <Timestamp value={previous.period_start} /> → <Timestamp value={previous.period_end} />{old && <> · 观测 #{old.observation_id} · <Timestamp short value={old.source_at} /> · 已用 {old.used_percent}%</>}</p>
    <p>当前周期 <Timestamp value={current.period_start} /> → <Timestamp value={current.period_end} /> · 观测 #{latest.observation_id} · <Timestamp short value={latest.source_at} /> · 已用 {latest.used_percent}%</p>
    {conflict.reset_observation && <p>重置后用量回落 · 观测 #{conflict.reset_observation.observation_id} · <Timestamp short value={conflict.reset_observation.source_at} /> · 已用 {conflict.reset_observation.used_percent}%</p>}
    {!old && <p>缺少旧窗口的原生观测。</p>}
  </div>;
}

function WeeklyIssuanceBreakdown({ issuance, confirmed }: { issuance: IssuancePlan; confirmed?: boolean }) {
  const reclaim = issuance.reclaim;
  const hasSurplus = issuance.contributions.some(item => item.advance_surplus !== undefined);
  return <>
    {hasSurplus && !reclaim && <p className="text-sm text-muted">本次回收 0.00 · 钱包净变动 {moneyText(issuance.delta ?? issuance.amount)}</p>}
    {reclaim && <>
      <Callout tone={reclaim.amount === "0" ? "info" : "warn"}>
        当前可用 {moneyText(reclaim.balance_before)} · 受保护余额 {moneyText(reclaim.protected)} · <strong>{confirmed ? "本次回收" : "可回收"} {moneyText(reclaim.amount)}</strong>
        {" · "}本次发放 {moneyText(issuance.amount)} · 钱包净变动 {moneyText(issuance.delta)} · 调整后 {moneyText(issuance.target)}
        {reclaim.unverified_credits ? <p>历史到账或回收凭据不完整，已暂停钱包回收。</p>
          : reclaim.conservative && <p>部分余额待核对，回收按可核实的额度计算。</p>}
      </Callout>
      {reclaim.cycles.length > 0 && <Table rows={reclaim.cycles} rowKey={row => row.pool_id + ":" + row.account_id} cols={[
        { key: "account", label: uiCopy.account, render: row => row.name },
        { key: "end", label: "重置", render: row => <Timestamp short value={row.period_end} /> },
        { key: "issued", label: "已发", render: row => moneyText(row.issued) },
        { key: "spent", label: "已用", render: row => moneyText(row.spent) },
      ]} />}
      {!!reclaim.credits?.length && <Table rows={reclaim.credits} rowKey={row => row.origin} cols={[
        { key: "source", label: "原发放", render: row => <span title={row.captures.join(", ")}>
          {row.origin.startsWith("issuance:") ? "发放 #" + row.origin.split(":")[1] : row.origin}
          {" · "}<Timestamp short value={row.cycle.period_end} />
        </span> },
        { key: "issued", label: "已发", render: row => moneyText(row.issued) },
        { key: "spent", label: "可核实已用", render: row => moneyText(row.spent) },
        { key: "recovered", label: "此前已回收", render: row => moneyText(row.recovered) },
        { key: "limit", label: hasSurplus ? "可回收上限" : "到期额度上限", render: row => row.complete ? moneyText(row.limit) : "待核对" },
        { key: "amount", label: "本次回收", render: row => moneyText(reclaim.recoveries?.find(item => item.origin === row.origin)?.amount ?? "0") },
      ]} />}
      {reclaim.repayments?.map(item => <p key={item.origin} className="text-sm text-muted">回收偿还旧欠额 {moneyText(item.amount)} · {item.origin}</p>)}
    </>}
    {issuance.contributions.length > 0 && <Table rows={issuance.contributions} rowKey={row => row.pool_id + ":" + row.account_id} cols={[
      { key: "account", label: uiCopy.account, render: row => <>{row.name}{row.manual_mode && <span className="block text-xs text-muted">{manualModes[row.manual_mode]}</span>}</> },
      { key: "end", label: "重置", render: row => <Timestamp short value={row.period_end} /> },
      { key: "gross", label: "应得", render: row => <span title={"合同 #" + row.contract_id}>{confirmed ? row.gross : moneyText(row.gross)} · {row.share_percent}%</span> },
      { key: "prior", label: "本周期已到账", render: row => <span title={row.advance_origin}>
        {row.prior_issued}
        {row.advance_surplus !== undefined && <span className="block text-sm text-muted">本期多发 {moneyText(row.advance_surplus)}</span>}
      </span> },
      { key: "amount", label: confirmed ? "本次已到账" : "本次发放额", render: row => confirmed ? row.amount : moneyText(row.amount) },
      { key: "debt", label: "新增待抵扣", render: row => confirmed ? row.debt : moneyText(row.debt) },
    ]} />}
    {issuance.contributions.map(({ account_id, name, settlement }) => settlement && <p key={account_id} className="text-sm text-muted">
      {name} · 截至 <Timestamp value={settlement.cutoff} /> · 本期钱包已用 {moneyText(settlement.spent)}
      {" · "}其中预发已用 {moneyText(settlement.advance_spent)} · 预发剩余 {moneyText(settlement.advance_remaining)}
      {" · "}历史抵扣 {moneyText(settlement.historical_offset)}
    </p>)}
    {issuance.contributions.flatMap(row => row.offsets.map(offset => <p key={row.account_id + ":" + offset.origin} className="text-sm text-muted">
      {row.name} 抵扣 {offset.amount} · {offset.origin} · <Timestamp short value={offset.cycle.period_end} />
      {offset.advance_usage && <span title={offset.advance_usage.captures.join(", ")}>
        {" · "}原预发 {offset.advance_usage.advance_origin} · 已用 {moneyText(offset.advance_usage.spent)} · 已回收 {moneyText(offset.advance_usage.recovered)}
      </span>}
    </p>))}
    {issuance.contributions.filter(row => row.tail !== "0").map(row => <p key={"tail:" + row.account_id} className="text-sm text-muted">
      {row.name} 精度尾差 {row.tail}
    </p>)}
    {issuance.contributions.filter(row => row.usage && (row.usage.unattributed_rows || row.usage.cost_issue_rows)).map(row => <p key={"usage:" + row.account_id} className="text-sm text-muted">
      {row.name}<UsageAnomalies usage={row.usage} />
    </p>)}
  </>;
}
function WeeklyWalletBreakdown({ group, time }: { group: GroupPlan; time: WeeklyWalletDialogProps["time"] }) {
  const rows = [...group.contributions, ...group.closed];
  const accountName = (cycle: GroupPlan["offsets"][number]["from"]) =>
    rows.find(row => row.pool_id === cycle.pool_id && row.account_id === cycle.account_id && row.period_end === cycle.period_end)?.name ?? cycle.account_id;
  return <>
    <Table rows={rows} rowKey={row => `${row.pool_id}:${row.account_id}:${row.period_end}`} cols={[
      { key: "account", label: uiCopy.account, render: row => row.name },
      { key: "end", label: "重置", render: row => <Timestamp short value={row.period_end} note={`周期开始 ${time(row.period_start)} · ${row.period_start}`} /> },
      { key: "share", label: "合同份额", render: row => <span title={`合同 #${row.contract_id}`}>{row.share_percent === "" ? "—" : `${row.share_percent}%`}</span> },
      { key: "gross", label: "应得", render: row => row.gross },
      { key: "used", label: "已用", render: row => row.spent },
      { key: "offset", label: "获抵 / 承担", render: row => `${row.covered} / ${row.used_to_cover}` },
      { key: "remaining", label: "剩余 / 未清", render: row => `${row.remaining} / ${row.debt}` },
    ]} />
    {group.offsets.map(item => <p key={`${item.from.account_id}:${item.from.period_end}:${item.to.account_id}:${item.to.period_end}:${item.at}`} className="text-sm text-muted">
      {accountName(item.from)} 为 {accountName(item.to)} 抵扣 {item.amount} · {time(item.at)}
    </p>)}
  </>;
}
export function WeeklyWalletDialog({ mode, pool, member, time, close, onApplied }: WeeklyWalletDialogProps) {
  const { refreshSession } = useApp();
  const [version, refresh] = useState(0);
  const [saved, setSaved] = useState<WeeklyWallet | null>(null);
  const [recommendation, setRecommendation] = useState<WeeklyWalletRecommendation | null>(null);
  const [confirmed, setConfirmed] = useState(false);
  const [rejectedBasis, setRejectedBasis] = useState<string | null>(null);
  const [applyNeedsReview, setApplyNeedsReview] = useState(false);
  const [historyID, setHistoryID] = useState<string | null>(null);
  const [enabled, setEnabled] = useState(false), [autoAllocate, setAutoAllocate] = useState(false);
  const [calibrateBalance, setCalibrateBalance] = useState(false);
  const [calibrationPreview, setCalibrationPreview] = useState<WeeklyWalletCalibrationPreview | null>(null);
  const [accounts, setAccounts] = useState<WeeklyWalletSubject[]>([]);
  const [capacities, setCapacities] = useState<Record<string, string>>({});
  const invalidCapacity = accounts.some(({ id }) => {
    const draft = capacities[id]?.trim() ?? "";
    return draft !== saved?.first_week_capacity?.[id] && !hasCentPrecision(draft);
  });
  const [saving, setSaving] = useState(false), [feedback, setFeedback] = useState<string | null>(null);
  const [queuedLocally, setQueuedLocally] = useState(false);
  const [queueTimedOut, setQueueTimedOut] = useState(false);
  const waitUntil = useRef(0);
  const readSequence = useRef(0);
  const request = useRef<AbortController | null>(null);
  const busy = useRef(false);
  const memberID = member?.id, poolID = pool?.id;
  const settings = mode === "settings";
  const target = pool ?? recommendation?.pool;
  const proposal = settings ? null : recommendation?.proposal;
  const queued = queuedLocally || recommendation?.recalculation_queued === true;
  const reference = settings ? undefined : recommendation?.reference;
  const proposedBasis = proposal?.basis;
  const basis = applyNeedsReview || proposedBasis === rejectedBasis ? null : proposedBasis;
  const group = proposal && "group" in proposal ? proposal.group : null;
  const plan = proposal && "plan" in proposal ? proposal.plan : null;
  const issuance = proposal && "issuance" in proposal ? proposal.issuance : null;
  const includesRecovery = issuance?.reclaim !== undefined && issuance.reclaim.amount !== "0";
  const onlyReclaim = includesRecovery && issuance.contributions.length === 0;
  const needsPreview = calibrateBalance && saved?.calibrate_balance !== true && calibrationPreview === null;
  const entries = saved ? [...(saved.issuances ?? []), ...(saved.groups ?? []), ...saved.entries] : [];
  const entryKey = (row: (typeof entries)[number]) => ("issuance" in row ? "issuance:" : "group" in row ? "wallet:" : "account:") + row.id;
  const history = entries.find(entry => entryKey(entry) === historyID);
  const visibleRead = useVisibleRead(!settings && !queued && !saving && recommendation);
  const live = settings ? null : visibleRead;
  useEffect(() => { setConfirmed(false); }, [basis, queued, proposal?.delta]);
  useEffect(() => {
    const abort = new AbortController();
    request.current = abort;
    const sequence = ++readSequence.current;
    void (async () => {
      try {
        const client = createPoolsClient(window.location.origin), options = { signal: abort.signal };
        const view = memberID ? await client.weeklyWalletRecommendation({ id: memberID }, options) : null;
        if (abort.signal.aborted || sequence !== readSequence.current) return;
        if (view && view.participant_id !== memberID) throw new Error("unexpected weekly member");
        setRecommendation(view);
        if (!view?.recalculation_queued) {
          setQueuedLocally(false);
          setQueueTimedOut(false);
        }
        if (!settings) return;
        const id = poolID ?? view?.pool?.id;
        if (!id) return;
        const [result, contract] = await Promise.all([client.weeklyWallet({ id }, options), client.get({ id }, options)]);
        if (abort.signal.aborted || sequence !== readSequence.current) return;
        if (result.pool_id !== id || contract.pool_id !== id || result.pool_revision !== contract.revision) throw new Error("unexpected weekly pool");
        setSaved(result); setEnabled(result.enabled); setAutoAllocate(result.auto_allocate);
        setCalibrateBalance(result.calibrate_balance === true);
        setCalibrationPreview(null);
        setAccounts(contract.accounts); setCapacities(result.first_week_capacity ?? {});
      } catch (error) {
        if (abort.signal.aborted || sequence !== readSequence.current) return;
        const failure = connectionFailure(error);
        if (!settings) { setRecommendation(null); setConfirmed(false); }
        setFeedback(current => current ?? failure.text);
        if ([401, 403].includes(failure.status)) void refreshSession();
      }
    })();
    return () => abort.abort();
  }, [memberID, poolID, settings, version, refreshSession, live]);

  useEffect(() => {
    if (settings || !memberID || !queued) {
      waitUntil.current = 0;
      return;
    }
    const abort = new AbortController();
    const client = createPoolsClient(window.location.origin);
    let next: number;
    waitUntil.current ||= performance.now() + 120_000;
    const expires = window.setTimeout(() => {
      window.clearTimeout(next);
      abort.abort();
      setQueueTimedOut(true);
    }, Math.max(0, waitUntil.current - performance.now()));
    async function poll() {
      if (!memberID || abort.signal.aborted) return;
      if (document.visibilityState !== "visible") {
        next = window.setTimeout(() => void poll(), 4_000);
        return;
      }
      const sequence = ++readSequence.current;
      try {
        const view = await client.weeklyWalletRecommendation({ id: memberID }, { signal: abort.signal });
        if (abort.signal.aborted || sequence !== readSequence.current) return;
        if (view.participant_id !== memberID) throw new Error("unexpected weekly member");
        setRecommendation(view);
        const waitingForUsage = view.state === "waiting_evidence" && !!view.issues?.some(issue => issue.reason === "usage_unavailable");
        setQueuedLocally(waitingForUsage);
        if (!view.recalculation_queued && !waitingForUsage) {
          window.clearTimeout(expires);
          setQueueTimedOut(false);
          return;
        }
      } catch (error) {
        if (abort.signal.aborted || sequence !== readSequence.current) return;
        const failure = connectionFailure(error);
        if (failure.status === 401 || failure.status === 403) {
          window.clearTimeout(expires);
          setFeedback(failure.text);
          void refreshSession();
          return;
        }
      }
      next = window.setTimeout(() => void poll(), 4_000);
    }
    next = window.setTimeout(() => void poll(), 4_000);
    return () => {
      abort.abort();
      window.clearTimeout(next);
      window.clearTimeout(expires);
    };
  }, [memberID, settings, queued, version, refreshSession]);

  function readAgain() {
    setSaved(null); setRecommendation(null); setConfirmed(false); setHistoryID(null); setCalibrationPreview(null); refresh(value => value + 1);
  }

  // One write at a time on the dialog's read signal; work aborted by a reload or close leaves the dialog alone.
  async function run(work: (signal: AbortSignal) => Promise<void>, failed: (failure: ReturnType<typeof connectionFailure>) => void) {
    if (busy.current || !request.current) return;
    busy.current = true; setSaving(true); setFeedback(null);
    const signal = request.current.signal;
    try {
      await work(signal);
    } catch (error) {
      if (!signal.aborted) failed(connectionFailure(error));
    } finally {
      busy.current = false;
      if (!signal.aborted) setSaving(false);
    }
  }

  async function recalculate() {
    if (!memberID || queued && !queueTimedOut) return;
    await run(async signal => {
      setConfirmed(false);
      const receipt = await createPoolsClient(window.location.origin).recalculateWeeklyWallet({ id: memberID }, { signal });
      if (signal.aborted) return;
      if (receipt.participant_id !== memberID) throw new Error("unexpected weekly wallet request");
      waitUntil.current = performance.now() + 120_000;
      setQueuedLocally(true);
      setQueueTimedOut(false);
      refresh(value => value + 1);
    }, failure => {
      setFeedback(failure.text);
      if ([401, 403, 404].includes(failure.status)) void refreshSession();
    });
  }

  async function confirmCycle(conflict: WeeklyWalletCycleConflict, decision: "same_cycle" | "new_cycle") {
    if (!conflict.previous_observation) return;
    await run(async signal => {
      await createPoolsClient(window.location.origin).resolveWeeklyWalletCycle({
        pool_id: conflict.current.pool_id, account_id: conflict.current.account_id,
        participant_id: conflict.participant_id, basis: conflict.basis, decision,
      }, { signal });
      if (signal.aborted) return;
      setFeedback("已保存周期核对。可在「周额度建议」重新计算。");
      readAgain();
    }, failure => {
      setFeedback(failure.status === 409 ? "周期依据已变，请重新读取。" : failure.text);
      if ([401, 403].includes(failure.status)) void refreshSession();
    });
  }

  async function save() {
    if (!saved || !target || invalidCapacity || needsPreview) return;
    const first_week_capacity = Object.fromEntries(accounts.flatMap(account => {
      const amount = capacities[account.id]?.trim();
      if (!amount) return [];
      const normalized = amount.includes(".") ? amount.replace(/0+$/, "").replace(/\.$/, "") : amount;
      return [[account.id, normalized]];
    }));
    const input = { id: target.id, pool_revision: saved.pool_revision, revision: saved.revision, enabled, auto_allocate: autoAllocate, calibrate_balance: calibrateBalance, first_week_capacity };
    await run(async signal => {
      const result = await createPoolsClient(window.location.origin).configureWeeklyWallet(input, { signal });
      if (signal.aborted) return;
      if (result.pool_id !== input.id || result.pool_revision !== input.pool_revision ||
        BigInt(result.revision) !== BigInt(input.revision) + 1n ||
        result.enabled !== input.enabled || result.auto_allocate !== input.auto_allocate || (result.calibrate_balance === true) !== input.calibrate_balance ||
        accounts.some(({ id }) => result.first_week_capacity?.[id] !== first_week_capacity[id])) {
        throw new Error("unexpected weekly wallet receipt");
      }
      setSaved(result); setFeedback("设置已保存。");
      if (memberID) readAgain();
    }, failure => {
      setSaved(null); setConfirmed(false);
      setFeedback(failure.status === 409 ? "设置已变。" : uiCopy.pendingResult + failure.text);
      if ([401, 403].includes(failure.status)) void refreshSession();
    });
  }

  async function apply() {
    if (!memberID || !target || !proposal || !basis || !confirmed || queued) return;
    await run(async signal => {
      setConfirmed(false);
      const receipt = await createPoolsClient(window.location.origin).applyWeeklyWallet({
        pool_id: target.id, participant_id: memberID, basis,
        ...(group ? { cutoff: group.cutoff } : {}),
        ...("reclaim_confirmation" in proposal && proposal.reclaim_confirmation ? { reclaim_confirmation: proposal.reclaim_confirmation } : {}),
      }, { signal });
      if (signal.aborted) return;
      const samePlan = "issuance" in receipt
        ? issuance && receipt.issuance.amount === issuance.amount &&
          receipt.issuance.outstanding_debt === issuance.outstanding_debt &&
          JSON.stringify(issuanceTerms(receipt.issuance)) === JSON.stringify(issuanceTerms(issuance))
        : "group" in receipt
        ? group && JSON.stringify(receipt.group) === JSON.stringify(group)
        : plan && JSON.stringify(receipt.plan) === JSON.stringify(plan);
      if (receipt.participant_id !== memberID || receipt.phase !== "reclaim" && receipt.period_end !== proposal.period_end || !samePlan) {
        throw new Error("unexpected weekly settlement receipt");
      }
      const operation = receipt.application_id ? `（${glossary.balanceAdjustment} #${receipt.application_id}）` : "";
      if (receipt.state === "pending" || receipt.state === "unknown") setApplyNeedsReview(true);
      const action = onlyReclaim ? "回收" : "正式结算";
      const noAdjustment = "issuance" in receipt && receipt.issuance.reclaim && receipt.issuance.delta === "0";
      setFeedback(noAdjustment && receipt.state === "applied" ? "已校准，无需调整。" : `${action}${entryStates[receipt.state]}${operation}。`);
      onApplied?.();
      readAgain();
    }, failure => {
      if (failure.reason) {
        setFeedback(failure.text);
        if (failure.reason === "BASIS_CHANGED") {
          setRejectedBasis(basis);
          refresh(value => value + 1);
        } else {
          setRecommendation(current => current?.proposal?.basis === basis
            ? { ...current, proposal: { ...current.proposal, basis: null } }
            : current);
        }
      } else {
        setApplyNeedsReview(true);
        setFeedback(`待核对，查看${glossary.adjustmentRecords}。` + failure.text);
        if ([401, 403].includes(failure.status)) {
          setSaved(null);
          setRecommendation(null);
          void refreshSession();
        }
      }
    });
  }

  async function previewCalibration(after = "") {
    if (!saved || !target) return;
    await run(async signal => {
      const result = await createPoolsClient(window.location.origin).previewWeeklyWalletCalibration({ id: target.id, after, limit: 25 }, { signal });
      if (signal.aborted) return;
      if (result.pool_id !== target.id || result.pool_revision !== saved.pool_revision) throw new Error("unexpected calibration preview");
      setCalibrationPreview(result);
    }, failure => {
      setFeedback(failure.text);
      if ([401, 403].includes(failure.status)) void refreshSession();
    });
  }

  const title = member ? `${settings ? "周额度设置" : uiCopy.weeklyRecommendation} · ${member.name}` : `周额度发放 · ${pool?.name}`;
  return <Modal open onClose={() => { if (!busy.current) close(); }} title={title} footer={<>
    {(settings || queued || feedback || proposal?.blocked_reason) && <Button disabled={saving} onClick={() => {
      setFeedback(null); setConfirmed(false);
      if (settings) readAgain();
      else refresh(value => value + 1);
    }}>{settings ? uiCopy.reload : "读取结果"}</Button>}
    {!settings && <Button disabled={saving || !memberID || queued && !queueTimedOut} onClick={() => void recalculate()}>重新计算</Button>}
    {settings && target && <Button disabled={!saved || saving || invalidCapacity || needsPreview || saved.state === "unavailable"} onClick={() => void save()}>保存设置</Button>}
    {basis && <Button variant="primary" disabled={saving || !confirmed || queued} onClick={() => void apply()}>
      {onlyReclaim ? "回收过期余额" : includesRecovery ? "确认结算" : issuance ? "确认发放" : "应用建议余额"}
    </Button>}
  </>}>
    <div className="space-y-3">
      {feedback && <Callout tone="info">{feedback}</Callout>}
      {!settings && !recommendation && !feedback && <p role="status" className="text-sm text-muted">读取建议…</p>}
      {!settings && recommendation?.generated_at && <p className="text-sm text-muted">生成于 {time(recommendation.generated_at)}</p>}
      {!settings && queued && (queueTimedOut
        ? <Callout tone="warn">后台暂未处理重算。请检查定时采集，可以读取结果或重新计算。</Callout>
        : <Callout tone="info">重算已排队。</Callout>)}
      {!settings && recommendation && !proposal && (!reference || recommendation.issues) && <Callout tone="info">
        {recommendation.state === "unavailable" && recommendation.pool ? "等待后台生成建议。" : recommendationStates[recommendation.state]}
        {recommendation.issues?.map((issue, index) => <div key={index}>{issue.account_id || issue.pool_id} · {issueLabels[issue.reason]}<UsageAnomalies usage={issue.usage} />
          {issue.cycle_conflict && <CycleConflictDetails conflict={issue.cycle_conflict} />}
        </div>)}
      </Callout>}
      {reference && <>
        {reference.truncated && <Callout tone="warn">只显示部分。</Callout>}
        {reference.accounts.length > 1 && <Callout tone="info">参考合计 {moneyText(reference.amount) ?? uiCopy.pendingReview}</Callout>}
        <Table rows={reference.accounts} rowKey={row => `${row.pool_id}:${row.account_id}`} cols={[
          { key: "name", label: uiCopy.account, render: row => row.name },
          { key: "share", label: "合同份额", render: row => row.share_percent === null ? "—" : `${row.share_percent}%` },
          { key: "amount", label: "参考周额度", align: "right", render: row => moneyText(row.amount) ?? "—" },
          { key: "basis", label: "依据", render: row => row.basis_at
            ? <><Timestamp short value={row.basis_at} /> · 已用 {row.used_percent}%</> : "—" },
          { key: "samples", label: "样本", render: row => `${row.samples}/3` },
          { key: "state", label: uiCopy.status, render: row => referenceReasons[row.reason] },
        ]} />
      </>}
      {plan && proposal && <Callout tone="info">
        份额 {plan.share_percent}% · 应得 {plan.gross} · 已用 {plan.spent} · 期初欠额 {plan.opening_debt} · 结转 {plan.debt}
        <div>余额 {plan.balance_before} → {plan.target} · 增减 {proposal.delta} · 重置 {time(proposal.period_end)}</div>
      </Callout>}
      {group && <>
        <Callout tone="info">余额 {group.balance_before} → {group.target} · 增减 {group.delta}</Callout>
        <WeeklyWalletBreakdown group={group} time={time} />
      </>}
      {issuance && <>
        {!issuance.reclaim && <Callout tone="info">本次发放 {moneyText(issuance.amount)} · 当前余额 {moneyText(issuance.balance) ?? "未报告"} · 冻结 {moneyText(issuance.frozen) ?? "未报告"} · 待抵扣余额 {moneyText(issuance.outstanding_debt)}</Callout>}
        <WeeklyIssuanceBreakdown issuance={issuance} />
        {recommendation?.issues?.map(issue => <div key={issue.account_id + issue.reason} className="text-sm text-muted">
          {issue.account_id || issue.pool_id} · {issueLabels[issue.reason]}<UsageAnomalies usage={issue.usage} />
          {issue.cycle_conflict && <CycleConflictDetails conflict={issue.cycle_conflict} />}
        </div>)}
      </>}
      {basis && includesRecovery && <p className="text-sm text-muted">确认结算将同时授权回收 {moneyText(issuance.reclaim!.amount)}。余额、冻结或保护额变化后需重新核对。</p>}
      {basis && <Checkbox label="确认专用钱包" checked={confirmed} disabled={saving || queued} onChange={setConfirmed} />}
      {proposal && !basis && (proposal.blocked_reason || !feedback) && <Callout tone="info">
        {proposal.blocked_reason ? weeklyWalletBlockText(proposal.blocked_reason) : recommendationStates.write_unavailable}
      </Callout>}
      {settings && recommendation && !target && <Callout tone="info">暂无启用池。</Callout>}
      {saved && <>
        {member && <p className="text-sm text-muted">当前发放设置 · {target?.name}</p>}
        <Badge tone={saved.state === "enabled" ? "ok" : "muted"}>{states[saved.state]}</Badge>
        {entries.some(row => row.state === "unknown" || row.state === "pending") && <Callout tone="warn">待核对 · 查{glossary.adjustmentRecords}</Callout>}
        <Checkbox label="开启半额预发" checked={enabled} disabled={saving || saved.state === "unavailable"} onChange={setEnabled} />
        <Checkbox label="自动正式发放" checked={autoAllocate} disabled={saving || saved.state === "unavailable"} onChange={setAutoAllocate} />
        <p className="text-sm text-muted">校准回收可核实的本期预发超额和到期未用额度，保留外部充值及无法归属的余额。</p>
        <Checkbox label="按应有余额校准" checked={calibrateBalance} disabled={saving || saved.state === "unavailable"} onChange={setCalibrateBalance} />
        {saved.cycle_conflicts?.map(conflict => <Callout key={conflict.basis} tone="warn">
          <p>{accounts.find(account => account.id === conflict.current.account_id)?.name ?? conflict.current.account_id} · 周期重叠，待核对</p>
          <CycleConflictDetails conflict={conflict} />
          <div className="mt-2 flex flex-wrap gap-2">
            <Button size="sm" disabled={saving || !conflict.previous_observation} onClick={() => void confirmCycle(conflict, "same_cycle")}>确认同一周期</Button>
            <Button size="sm" disabled={saving || !conflict.reset_observation}
              onClick={() => void confirmCycle(conflict, "new_cycle")}>确认独立重置</Button>
          </div>
        </Callout>)}
        <Button disabled={saving} onClick={() => void previewCalibration()}>校准预演</Button>
        {calibrationPreview && <>
          <Table rows={calibrationPreview.rows} rowKey={row => row.participant_id} cols={[
            { key: "name", label: uiCopy.participant, render: row => row.name },
            { key: "balance", label: "当前可用", render: row => moneyText(row.balance_before) ?? "—" },
            { key: "protected", label: "受保护余额", render: row => moneyText(row.protected) ?? "—" },
            { key: "reclaim", label: "回收", render: row => moneyText(row.reclaim) ?? "—" },
            { key: "target", label: "调整后", render: row => moneyText(row.target) ?? "—" },
            { key: "read", label: "读数时间", render: row => <Timestamp short value={row.read_at} /> },
            { key: "state", label: uiCopy.status, render: row => ({ ready: "就绪", conservative: "部分用量待齐", pending: "调整待确认", unavailable: "校准未就绪" }[row.state]) },
          ]} />
          {calibrationPreview.next_after && <Button disabled={saving} onClick={() => void previewCalibration(calibrationPreview.next_after ?? "")}>下一页</Button>}
        </>}
        {accounts.map(account => <label key={account.id} className="block space-y-1 text-sm">
          <span>{account.name} · 首周容量</span>
          <Input inputMode="decimal" placeholder="等待正式估算" value={capacities[account.id] ?? ""} disabled={saving || saved.state === "unavailable"}
            onChange={event => setCapacities({ ...capacities, [account.id]: event.target.value })} />
        </label>)}
        {invalidCapacity && <p role="alert" className="text-sm text-bad">首周容量最多保留两位小数。</p>}
      <a className="text-sm underline" href={"/console/balances?history_pool="+saved.pool_id+(memberID ? "&participant="+memberID : "")}>历史对账</a>
      <Table rows={memberID ? entries.filter(row => row.participant_id === memberID) : entries} rowKey={entryKey} cols={[
          { key: "member", label: uiCopy.participant, render: row => row.name },
          { key: "time", label: "重置", render: row => <Timestamp short value={row.period_end} /> },
          { key: "phase", label: "阶段", render: row => row.phase === "advance" ? "预发" : row.phase === "reclaim" ? "回收" : "正式分配" },
          { key: "gross", label: "应得", render: row => "issuance" in row
            ? row.issuance.contributions.filter(source => source.pool_id === saved.pool_id).map(source => `${source.name} ${source.gross}`).join(" · ") : "group" in row
            ? row.group.contributions.filter(source => source.pool_id === saved.pool_id).map(source => `${source.name} ${source.gross}`).join(" · ") : row.plan.gross },
          { key: "used", label: "旧账已用", render: row => "issuance" in row ? "—" : "group" in row
            ? row.group.contributions.filter(source => source.pool_id === saved.pool_id).map(source => source.spent).join(" · ") : row.plan.spent },
          { key: "target", label: "到账 / 旧余额", render: row => "issuance" in row
            ? row.state === "applied" ? row.issuance.amount : "—" : "group" in row ? row.group.target : row.plan.target },
          { key: "debt", label: "待抵扣 / 旧欠额", render: row => "issuance" in row
            ? row.issuance.contributions.filter(source => source.pool_id === saved.pool_id).map(source => source.debt).join(" · ") : "group" in row
            ? row.group.contributions.filter(source => source.pool_id === saved.pool_id).map(source => source.debt).join(" · ") : row.plan.debt },
          { key: "state", label: uiCopy.status, render: row => `${entryStates[row.state]}${row.application_id ? ` · ${glossary.balanceAdjustment} #${row.application_id}` : ""}` },
          { key: "detail", label: "分账", render: row => "group" in row || "issuance" in row
            ? <Button size="sm" onClick={() => setHistoryID(historyID === entryKey(row) ? null : entryKey(row))}>{historyID === entryKey(row) ? "收起分账" : "查看分账"}</Button> : "—" },
        ]} />
        {history && "group" in history && <>
          <Callout tone="info">账目 #{history.id} · {entryStates[history.state]} · 本次增减 {history.group.delta}</Callout>
          <WeeklyWalletBreakdown group={history.group} time={time} />
        </>}
        {history && "issuance" in history && <>
          <Callout tone="info">账目 #{history.id} · {entryStates[history.state]}</Callout>
          {history.usage_revised && <Callout tone="warn">结算后用量已重新发布，请按原截止时间核对差异。原回执和金额保持不变。</Callout>}
          <WeeklyIssuanceBreakdown issuance={history.issuance} confirmed={history.state === "applied"} />
        </>}
      </>}
    </div>
  </Modal>;
}
