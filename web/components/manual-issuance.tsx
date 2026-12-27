"use client";

import { useEffect, useRef, useState } from "react";
import { createPoolsClient } from "@sub-pool/contracts/client";
import { manualIssuanceInput, type ManualIssuanceInput, type ManualIssuanceBatch, type ManualIssuanceItem } from "@sub-pool/contracts/pools";
import { Badge, Button, Callout, Checkbox, Field, Input, Modal, Select } from "@/components/ui";
import { Timestamp } from "@/components/timestamp";
import { useApp } from "@/lib/store";
import { connectionFailure } from "@/lib/connection-data";
import { usePoolData } from "@/lib/use-pool-data";
import { moneyText } from "@/lib/money";
import { currentManualItems, manualDistributions, manualMembers, manualModes, manualSources, manualTotal, reclaimLimit } from "@/lib/manual-issuance";

type Entry = { poolID?: string; memberID?: string; onApplied?: () => void };
const stateText = { draft: "等待预览", ready: "待确认", blocked: "已阻止", applied: "已确认", pending: "处理中", unknown: "待核对", not_dispatched: "未派发" };
const effects = {
  advance: "现在增加这笔额度，正式结算时抵扣已预发部分。",
  gift: "独立赠送，不抵扣本周应得，不自动回收。",
  fixed: "输入本周正式目标。会扣除已用和剩余预发，确认后该周期不再自动补发。",
  week_extra: "增加本周可用额，到期按池校准规则处理。下周基数不变。",
  raise: "增加本周可用额，同时提高下周半额预发的计算基数。",
  permanent: "本次追加不自动回收，下周基数不变。",
};
const reasons: Record<string, string> = {
  USAGE_UNAVAILABLE: "用量尚未核实。等待采集完成后重算，或选择明确金额预发。",
  NOT_SETTLED: "尚未正式结算，请选择提前发放。", ALREADY_SETTLED: "本期已结算，请选择结算后追加。",
  NO_PREVIOUS_FORMAL: "没有上周正式额度。可改选明确金额。", REFERENCE_UNAVAILABLE: "参考估算缺失或已过期，可改选明确金额。",
  PENDING_ADJUSTMENT: "同一钱包有未决操作，先核对原单。", BASIS_CHANGED: "账号、合同、授权或余额已变化，请重新预览。",
  CYCLE_UNAVAILABLE: "当前周期未确定，先核对账号观测和重置时间。", WALLET_FIELDS_UNVERIFIED: "无法核实余额或冻结金额。",
  MONITORING_DISABLED: "请先开启采集。", PARTICIPANT_OR_POOL_UNAVAILABLE: "请核对参与者、绑定和池状态。",
  UPSTREAM_BUSY: "上游繁忙，请稍后重试。", RATE_LIMITED: "上游请求已限流，请稍后重新预览。",
  NATIVE_WALLET_WRITE_UNCONFIRMED: "未能确认到账，请核对原操作，切勿重复发放。",
  NATIVE_WALLET_PRECONDITION_CHANGED: "派发前检查未通过，请重新预览。", WRITE_GRANT_REQUIRED: "请先在连接与采集页授权写入钱包。",
  ready: "已达标", source_stale: "已过期", collecting_samples: "样本不足", below_minimum_usage: "已用不足 20%",
  unstable_estimate: "估算不稳定", waiting_actual_cost: "待核对实际扣费", waiting_estimate: "尚无估算", waiting_latest_estimate: "等待最新费用",
};
const choices = (values: Record<string,string>) => Object.entries(values).map(([value, label]) => ({ value, label }));
const toggle = (ids: string[], id: string) => ids.includes(id) ? ids.filter(v => v !== id) : [...ids, id];

export function ManualIssuanceButton({ label = "手动发放", ...entry }: Entry & { label?: string }) {
  const { isAdmin, auth } = useApp();
  const [opened, setOpened] = useState<number | null>(null);
  if (!isAdmin) return null;
  return <>
    <Button size="sm" onClick={() => setOpened(auth.epoch)}>{label}</Button>
    {opened === auth.epoch && <ManualDialog {...entry} close={() => setOpened(null)} />}
  </>;
}

function ManualDialog({ poolID, memberID, onApplied, close }: Entry & { close: () => void }) {
  const { refreshSession } = useApp();
  const data = usePoolData(false);
  const [poolIDs, setPoolIDs] = useState<string[]>(poolID ? [poolID] : []);
  const [excluded, setExcluded] = useState<string[]>([]);
  const [memberIDs, setMemberIDs] = useState<string[]>(memberID ? [memberID] : []);
  const [search, setSearch] = useState(""), [page, setPage] = useState(0);
  const [mode, setMode] = useState<ManualIssuanceInput["mode"]>("advance");
  const [source, setSource] = useState<ManualIssuanceInput["source"]>("amount");
  const [distribution, setDistribution] = useState<ManualIssuanceInput["distribution"]>("each");
  const [amount, setAmount] = useState(""), [note, setNote] = useState("");
  const [custom, setCustom] = useState(false), [values, setValues] = useState<Record<string, string>>({});
  const [batch, setBatch] = useState<ManualIssuanceBatch | null>(null);
  const [historyID, setHistoryID] = useState("");
  const [checked, setChecked] = useState<string[]>([]);
  const [busy, setBusy] = useState(""), [error, setError] = useState("");
  const [availability, setAvailability] = useState<{ scope: string; reference: boolean; previous: boolean; failed?: boolean }>();
  const running = useRef<AbortController | null>(null);
  useEffect(() => () => running.current?.abort(), []);
  const pools = data.pools.filter(p => p.enabled && p.source_current);
  const selected = pools.filter(p => poolIDs.includes(p.pool_id));
  const members = manualMembers(selected);
  const chosen = new Set(memberIDs);
  const targets = members.filter(m => chosen.has(m.id));
  const filtered = members.filter(m => m.name.toLowerCase().includes(search.trim().toLowerCase()));
  const rows = currentManualItems(batch?.items ?? []);
  const ready = rows.filter(row => row.state === "ready");
  const needsConsent = ready.some(row => reclaimLimit(row) && !checked.includes(row.request_id));
  const explicit = source === "amount", split = custom && selected.length > 1;
  const extra = ["week_extra", "raise", "permanent"].includes(mode);
  const sourcePools = selected.map(p => ({ id: p.pool_id, revision: p.revision, accounts: p.accounts.filter(a => !excluded.includes(a.id)).map(a => a.id) }));
  const scope = !batch && targets.length && sourcePools.every(p => p.accounts.length > 0)
    ? JSON.stringify({ pools: sourcePools, members: targets.map(m => m.id) }) : "";
  const available = availability?.scope === scope ? availability : undefined;
  useEffect(() => {
    if (!scope) return;
    const controller = new AbortController();
    const timer = setTimeout(async () => {
      try {
        const result = await createPoolsClient(window.location.origin).manualIssuanceSources(JSON.parse(scope), { signal: controller.signal });
        if (!controller.signal.aborted) setAvailability({ scope, ...result });
      } catch (e) {
        if (controller.signal.aborted) return;
        setAvailability({ scope, reference: false, previous: false, failed: true });
        if ([401, 403].includes(connectionFailure(e).status)) void refreshSession();
      }
    }, 200);
    return () => { clearTimeout(timer); controller.abort(); };
  }, [scope, refreshSession]);

  function editValue(key: string, value: string) { setValues(prev => ({ ...prev, [key]: value })); }
  function chooseMembers(ids: string[]) { setMemberIDs(ids); setError(""); setSource("amount"); }
  function choosePool(id: string) {
    const next = toggle(poolIDs, id);
    setPoolIDs(next); setPage(0); setSearch("");
    const possible = new Set(manualMembers(pools.filter(p => next.includes(p.pool_id))).map(m => m.id));
    chooseMembers(memberIDs.filter(member => possible.has(member) || member === memberID));
  }

  async function run(label: string, action: (client: ReturnType<typeof createPoolsClient>, signal: AbortSignal) => Promise<void>) {
    if (running.current) return;
    const controller = new AbortController();
    running.current = controller; setError(""); setBusy(label);
    try { await action(createPoolsClient(window.location.origin), controller.signal); }
    catch (e) {
      if (controller.signal.aborted) return;
      const failure = connectionFailure(e);
      if ([401, 403].includes(failure.status)) { close(); void refreshSession(); return; }
      setError(failure.status === 400 ? "请核对分配口径、份额和逐池合计。金额至少为 0.01，每项都应有可分配额度。"
        : failure.status === 409 ? "名单、依据或请求状态已变，请读取最新批次或重新预览。"
        : "请求中断。先读取批次结果，核对已派发的原操作。");
    } finally { running.current = null; setBusy(""); }
  }

  function showBatch(result: ManualIssuanceBatch) {
    if (!result.id) { setError("没有可读取的批次。"); return; }
    setHistoryID(result.id); setBatch(result); setChecked([]);
    setAvailability(undefined);
  }
  const load = (id: string) => run("读取中", async (client, signal) => showBatch(await client.getManualIssuance({ id }, { signal })));

  function preview() {
    const parsed = manualIssuanceInput.safeParse({
      mode, source, distribution: explicit ? distribution : "basis", note: note.trim(),
      split: !explicit ? "basis" : selected.length === 1 ? "single" : split ? "custom" : "weighted",
      ...(explicit && distribution !== "individual" && { amount: amount.trim() }),
      pools: sourcePools,
      members: targets.map(m => ({
        id: m.id, ...(explicit && distribution === "individual" && { amount: values[m.id]?.trim() }),
        ...(explicit && split && { splits: m.pools.map(p => ({ id: p.id, amount: values[m.id + p.id]?.trim() })) }),
      })),
    });
    if (!parsed.success || selected.length !== poolIDs.length || targets.length !== memberIDs.length) {
      setError("请核对来源池、账号和名单。金额为正数，最多两位小数，逐池分账须与每人金额相符。"); return;
    }
    void run("生成名单", async (client, signal) => {
      const draft = await client.planManualIssuance(parsed.data, { signal });
      showBatch(draft);
      await processRows(client, signal, draft, "preview");
    });
  }

  async function processRows(client: ReturnType<typeof createPoolsClient>, signal: AbortSignal, current: ManualIssuanceBatch, action: "preview" | "apply" | "retry", retryID?: string) {
    const items = [...current.items];
    const work = currentManualItems(items).filter(row => action === "apply" ? row.state === "ready"
      : action === "preview" ? row.state === "draft" : row.request_id === retryID && row.state === "not_dispatched");
    for (const [index, row] of work.entries()) {
      if (signal.aborted) return;
      setBusy((action === "apply" ? "正在确认 " : "正在预览 ") + (index + 1) + " / " + work.length);
      const limit = reclaimLimit(row);
      const next = action === "apply"
        ? await client.applyManualIssuance({ request_id: row.request_id, basis: row.basis!, ...(limit && checked.includes(row.request_id) && { reclaim_limit: limit }) }, { signal })
        : await client.previewManualIssuance({ request_id: row.request_id, retry: action === "retry" }, { signal });
      if (next.batch_id !== current.id || next.participant_id !== row.participant_id ||
        (action === "retry" ? next.replaces !== row.request_id : next.request_id !== row.request_id)) throw new Error("批次结果不符");
      if (action === "retry") items.push(next);
      else items[items.indexOf(row)] = next;
      setBatch({ id: current.id, items: [...items] });
    }
    showBatch({ id: current.id, items });
  }
  const execute = (action: "preview" | "apply" | "retry", id?: string) =>
    batch && void run("读取中", (client, signal) => processRows(client, signal, batch, action, id));
  const draft = rows.some(row => row.state === "draft");
  function dismiss() {
    if (busy) return;
    close();
    if (rows.some(row => row.state === "applied")) onApplied?.();
  }
  return <Modal open wide title="手动发放" onClose={dismiss} footer={<>
    <Button disabled={!!busy} onClick={dismiss}>关闭</Button>
    {batch && rows.every(row => row.state === "ready" || row.state === "blocked" || row.state === "draft") &&
      <Button disabled={!!busy} onClick={() => { setBatch(null); setChecked([]); setError(""); setSource("amount"); }}>返回修改</Button>}
    {!batch ? <Button variant="primary" disabled={!!busy || !data.ready || !scope || (source !== "amount" && !available?.[source])} onClick={preview}>预览发放</Button>
      : draft ? <Button disabled={!!busy} onClick={() => execute("preview")}>继续预览</Button>
      : ready.length > 0 && <Button variant="primary" disabled={!!busy || needsConsent || !!error} onClick={() => execute("apply")}>确认发放 {ready.length} 人</Button>}
  </>}>
    <div className="space-y-4 text-[13px]">
      {busy && <p role="status" className="text-muted">{busy}</p>}
      {error && <Callout tone="bad">{error}</Callout>}
      {batch ? <>
        <div className="flex flex-wrap items-center gap-2">
          <span className="break-all">批次 {batch.id}</span>
          <Button size="sm" disabled={!!busy} onClick={() => load(batch.id)}>刷新批次结果</Button>
        </div>
        <ManualReview items={batch.items} checked={checked} toggleCheck={id => setChecked(toggle(checked, id))}
          retry={id => execute("retry", id)} busy={!!busy} />
      </> : <>
        <details className="text-muted">
          <summary className="cursor-pointer">查找历史批次</summary>
          <div className="mt-2 flex gap-2"><Input aria-label="批次号" placeholder="留空读取最近一批" value={historyID} onChange={e => setHistoryID(e.target.value)} />
            <Button disabled={!!busy} onClick={() => load(historyID.trim())}>读取批次</Button></div>
        </details>
        {data.error && <Callout tone="bad">{data.error}</Callout>}
        <fieldset disabled={!!busy} className="space-y-4">
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="发放阶段"><Select value={extra ? "after" : "before"} onChange={e => setMode(e.target.value === "after" ? "week_extra" : "advance")}
              options={[{value:"before", label:"正式结算前"},{value:"after", label:"结算后追加"}]} /></Field>
            <Field label="处理方式"><Select value={mode} onChange={e => setMode(e.target.value as typeof mode)}
              options={choices(manualModes).slice(extra ? 3 : 0, extra ? 6 : 3)} /></Field>
          </div>
          <Callout>{effects[mode]}</Callout>
          <div className="space-y-2">
            <h4 className="font-semibold">来源池与账号</h4>
            {!data.ready ? <p>读取合同中…</p> : !pools.length ? <p>当前没有启用的来源池。</p> : pools.map(p => <div key={p.id}>
              <Checkbox checked={poolIDs.includes(p.pool_id)} onChange={() => choosePool(p.pool_id)}
                label={p.name + " · 合同 v" + p.revision + " · " + p.participants.length + " 人"} />
              {poolIDs.includes(p.pool_id) && <div className="mt-1 flex flex-wrap gap-x-4 gap-y-1 pl-5">
                {p.accounts.map(a => <Checkbox key={a.id} label={a.name + " · " + a.upstream_id} checked={!excluded.includes(a.id)}
                  onChange={() => { setExcluded(toggle(excluded, a.id)); setSource("amount"); }} />)}
              </div>}
            </div>)}
          </div>
          {selected.length > 0 && <div className="space-y-2">
            <div className="flex flex-wrap items-center gap-2">
              <h4 className="font-semibold">参与者 · 已选 {targets.length} 人</h4>
              <Button size="sm" onClick={() => chooseMembers([...new Set([...memberIDs, ...filtered.map(m => m.id)])])}>
                {search ? "全选搜索结果" : selected.length === 1 ? "选择整池" : "选择全部成员"}（{filtered.length}）</Button>
              <Button size="sm" variant="ghost" onClick={() => chooseMembers([])}>清空选择</Button>
            </div>
            <Input aria-label="筛选参与者" placeholder="按名称筛选，翻页保留已选成员" value={search}
              onChange={e => { setSearch(e.target.value); setPage(0); }} />
            {filtered.slice(page * 10, page * 10 + 10).map(m => <Checkbox key={m.id} checked={chosen.has(m.id)}
              onChange={() => chooseMembers(toggle(memberIDs, m.id))} label={m.name + " · " + m.pools.map(p => p.name + " " + p.share + "%").join(" / ")} />)}
            {!filtered.length && <p className="text-muted">当前范围没有匹配的参与者。</p>}
            {filtered.length > 10 && <div className="flex items-center gap-2">
              <Button size="sm" disabled={page === 0} onClick={() => setPage(page - 1)}>上一页</Button>
              第 {page + 1} 页
              <Button size="sm" disabled={(page + 1) * 10 >= filtered.length} onClick={() => setPage(page + 1)}>下一页</Button>
            </div>}
          </div>}
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="金额依据">
              <select className="w-full rounded-md border border-line bg-surface px-2.5 py-1.5" value={source}
                onChange={e => setSource(e.target.value as typeof source)}>
                <option value="amount">{manualSources.amount}</option>
                <option value="reference" disabled={!available?.reference}>{manualSources.reference}</option>
                <option value="previous" disabled={!available?.previous}>{manualSources.previous}</option>
              </select>
            </Field>
            {explicit && <Field label="分配方式"><Select value={distribution} options={choices(manualDistributions).slice(0, 4)}
              onChange={e => setDistribution(e.target.value as typeof distribution)} /></Field>}
            {explicit && distribution !== "individual" && <Field label={(distribution === "each" ? "每人" : "合计") + (mode === "fixed" ? "本周目标额" : "本次增加额")}>
              <Input inputMode="decimal" value={amount} placeholder="0.00" onChange={e => setAmount(e.target.value)} /></Field>}
            {explicit && selected.length > 1 && <Field label="跨池分账"><Select options={["按合同份额", "逐池指定"]}
              value={custom ? "逐池指定" : "按合同份额"} onChange={e => setCustom(e.target.value === "逐池指定")} /></Field>}
          </div>
          {scope && <p className="text-xs text-muted">{!available ? "正在核对参考和上周依据…" : available.failed ? "未能读取依据。仍可明确输入金额。" : <>
            {!available.reference && "暂无可用的当前参考，可能缺样本或已过期。"}
            {!available.previous && "没有上周已确认的正式额度。"}
          </>}</p>}
          {explicit && (distribution === "individual" || split) && targets.map(m => <div key={m.id} className="grid gap-2 rounded-md border border-line p-3 sm:grid-cols-2">
            {distribution === "individual" && <Field label={m.name + (mode === "fixed" ? " · 本周目标额" : " · 本次增加额")}>
              <Input inputMode="decimal" value={values[m.id] ?? ""} onChange={e => editValue(m.id, e.target.value)} /></Field>}
            {split && m.pools.map(p => <Field key={p.id} label={m.name + " · " + p.name}>
              <Input inputMode="decimal" value={values[m.id + p.id] ?? ""} onChange={e => editValue(m.id + p.id, e.target.value)} /></Field>)}
          </div>)}
          <p className="text-xs text-muted">{explicit ? "最多两位小数。总额的余分按最大余数分配，同余数按稳定编号排序。" : "逐账号读取已选依据。依据不足的成员不会执行，也不会把金额改分给别人。"}</p>
          <Field label="备注（可选）"><Input value={note} onChange={e => setNote(e.target.value)} maxLength={512} /></Field>
        </fieldset>
      </>}
    </div>
  </Modal>;
}

function ManualReview({ items, checked, toggleCheck, retry, busy }: {
  items: ManualIssuanceItem[]; checked: string[]; toggleCheck: (id: string) => void; retry: (id: string) => void; busy: boolean;
}) {
  const rows = currentManualItems(items), first = rows[0];
  if (!first) return null;
  const ready = rows.filter(r => r.state === "ready");
  const applied = rows.filter(r => r.state === "applied");
  const net = (group: ManualIssuanceItem[]) => manualTotal(group.map(r => r.issuance?.delta ?? r.issuance?.amount ?? "0"));
  return <>
    <div className="space-y-1 rounded-lg bg-surface-2 p-3">
      <h4 className="font-semibold">{manualModes[first.mode]} · {manualSources[first.source]} · {manualDistributions[first.distribution]}</h4>
      <p>{effects[first.mode]}</p>
      <p>共 {rows.length} 人 · 已确认 {applied.length} 人，净变动 {net(applied)} · 待确认 {ready.length} 人</p>
      {ready.length > 0 && <p className="font-medium">发放合计 {manualTotal(ready.map(r => r.issuance!.amount))} · 回收 {manualTotal(ready.map(r => reclaimLimit(r) ?? "0"))} · 净变动 {net(ready)}</p>}
      {first.note && <p className="break-words">备注　{first.note}</p>}
    </div>
    {rows.some(row => row.usage_pending) && <Callout tone="warn">部分用量待核算。仅允许明确金额预发，正式结算时将按已发和实际消耗补差。</Callout>}
    {rows.map(row => {
      const plan = row.issuance, limit = reclaimLimit(row);
      const original = row.replaces && items.find(item => item.request_id === row.replaces);
      return <section key={row.request_id} className="space-y-2 rounded-lg border border-line p-3">
        <div className="flex flex-wrap items-center gap-2">
          <strong className="break-all">{row.name}</strong>
          <Badge tone={row.state === "applied" ? "ok" : row.state === "ready" ? "brand" : "warn"}>{stateText[row.state]}</Badge>
          {row.usage_pending && <Badge tone="warn">待核算</Badge>}
          {row.application_id && <a className="text-brand underline" target="_blank" rel="noreferrer" href={"/console/balances?operation=" + row.application_id}>核对原操作 #{row.application_id}</a>}
          {row.state === "not_dispatched" && <Button size="sm" disabled={busy} onClick={() => retry(row.request_id)}>仅重新预览此人</Button>}
        </div>
        {original && <p className="text-xs text-muted">原请求 {original.request_id} · {stateText[original.state]}
          {original.application_id && <a className="ml-2 underline" href={"/console/balances?operation=" + original.application_id}>原操作 #{original.application_id}</a>}</p>}
        {row.reason && row.state !== "applied" && <p className="text-warn">{reasons[row.reason] ?? row.reason}</p>}
        {plan && <div className="flex flex-wrap gap-x-4 gap-y-1">
          <span>余额 {moneyText(plan.balance)} · 冻结 {moneyText(plan.frozen)}</span>
          <span>本次发放 {moneyText(plan.amount)}</span><span>回收 {moneyText(limit ?? "0")}</span>
          <strong>净变动 {moneyText(plan.delta ?? plan.amount)}</strong><span>预计余额 {moneyText(row.expected_balance)}</span>
        </div>}
        {row.lines.map(line => {
          const part = plan?.contributions.find(p => p.pool_id === line.pool_id && p.account_id === line.account_id);
          return <div key={line.pool_id + line.account_id} className="space-y-1 border-t border-line pt-2 text-[12px] text-muted">
            <p className="font-medium text-ink">{line.pool_name} · {line.name} · 份额 {line.share_percent}% · 到期 <Timestamp short value={line.period_end} /></p>
            <p>参考 {moneyText(line.reference) ?? "不可用"}（{reasons[line.confidence] ?? line.confidence}，{line.samples} 个样本）
              {line.reference_at && <Timestamp short value={line.reference_at} />} · 上周正式 {moneyText(line.previous) ?? "无已确认记录"}
              {line.previous_at && <Timestamp short value={line.previous_at} />}</p>
            {part && <p>{row.mode === "fixed" ? "本周应得" : "本次分配"} {moneyText(line.amount)} · 本周已用 {moneyText(line.spent) ?? "待核算"} · {row.state === "applied" ? "已发" : "计划发放"} {moneyText(part.amount)}
              {part.tail !== "0" && " · 未入账尾差 " + part.tail}</p>}
            {part?.settlement && <p>已发 {moneyText(part.prior_issued)} · 预发已用 {moneyText(part.settlement.advance_spent)} · 扣除预发剩余 {moneyText(part.settlement.advance_remaining)} · 历史抵扣 {moneyText(part.settlement.historical_offset)} · 核算至 <Timestamp short value={part.settlement.cutoff} /></p>}
          </div>;
        })}
        {row.state === "ready" && limit && <Callout tone="warn"><Checkbox disabled={busy} checked={checked.includes(row.request_id)}
          onChange={() => toggleCheck(row.request_id)} label={"单独确认从 " + row.name + " 回收，扣款上限 " + moneyText(limit)} /></Callout>}
      </section>;
    })}
  </>;
}
