"use client";

import { useEffect, useState } from "react";
import { createWalletApplicationsClient } from "@sub-pool/contracts/client";
import { historyQuery, type CorrectionPreview, type WalletHistoryEntry, type WalletHistoryPage } from "@sub-pool/contracts/wallet-applications";
import { Button, Callout, Checkbox, Field, Grid, Input, Modal, Select } from "@/components/ui";
import { CursorNavigation } from "@/components/cursor-navigation";
import { DateTimeField } from "@/components/date-time-field";
import { Timestamp } from "@/components/timestamp";
import { usePoolData } from "@/lib/use-pool-data";
import { connectionFailure } from "@/lib/connection-data";
import { useApp } from "@/lib/store";

const client = () => createWalletApplicationsClient(window.location.origin);
const state = { confirmed: "已核实到账", zero: "已结算 · 净零", local: "欠额", not_dispatched: "确认未派发", unknown: "原操作待核对", applied: "已完成", pending: "处理中" };
const kinds = { credit: "补发", recover: "回收", waive: "减免" };
const phase: Record<string,string> = { advance: "预发", settlement: "正式结算", reclaim: "周回收", debt: "跨期欠额", issue: "临时发放", recover: "临时回收", transfer: "临时转出", return: "返还" };
const finding: Record<string,string> = {
  missing_contract: "缺少原合同", missing_rule: "缺少当期规则版本", unsplit: "缺少分账证据", missing_evidence: "消费或预发凭据不足",
  check_original: "请核对原操作", interrupted: "归属中断，已暂停自动抵扣", incorrect_offset: "抵扣有误", replaced: "已由其他发放处理",
  missing: "漏发", short: "少发", excess: "多发，待核实可回收额", duplicate: "重复发放", missed_recovery: "漏回收", pending_correction: "纠错待核对",
};
type Line = WalletHistoryEntry["lines"][number];
const failure = (e: unknown) => {
  const f = connectionFailure(e);
  return f.status === 409 ? "依据已变化或钱包暂不可操作。请重读原记录后再预览。" : f.text;
};
function Receipt({ id }: { id: string }) {
  return <a className="underline" href={"/console/balances?operation=" + id}>核对原操作 #{id}</a>;
}

function Correction({ record, line, done }: { record: string; line: Line; done: (message: string) => void }) {
  const [amount,setAmount] = useState(""), [reason,setReason] = useState("");
  const [preview,setPreview] = useState<CorrectionPreview>(), [debit,setDebit] = useState(false);
  const [busy,setBusy] = useState(false), [error,setError] = useState("");
  if (!line.action) return null;
  const label = kinds[line.action];
  async function submit() {
    if (busy) return;
    setBusy(true); setError("");
    try {
      const input = { record, origin: line.origin, amount: amount.trim(), reason: reason.trim() };
      if (!preview) {
        const p = await client().correctionPreview(input);
        if (p.record !== record || p.origin !== line.origin || p.kind !== line.action || p.amount !== input.amount || p.reason !== input.reason) throw new Error();
        setPreview(p);
      } else {
        const r = await client().correct({ ...input, id: preview.id, basis: preview.basis, debit });
        if (r.id !== preview.id || r.kind !== preview.kind) throw new Error();
        done(label + " " + r.amount + " · " + state[r.state] + (r.application_id ? " · 操作 #" + r.application_id : " · 钱包余额不变"));
      }
    } catch (e) {
      if (preview) done("提交结果需核实。请查看原记录的处理回执，勿重复调整。" + failure(e));
      else setError(failure(e));
    } finally { setBusy(false); }
  }
  const exceeds = preview && Number(preview.amount) > Number(preview.limit);
  return <div className="space-y-2 rounded-md bg-surface-2 p-3">
    {!preview ? <>
      <Grid cols={2}>
        <Field label={label+"金额"}><Input inputMode="decimal" placeholder="最多两位小数" value={amount} disabled={busy} onChange={e => setAmount(e.target.value)} /></Field>
        <Field label="处理原因"><Input value={reason} disabled={busy} maxLength={160} onChange={e => setReason(e.target.value)} /></Field>
      </Grid>
      <Button size="sm" disabled={busy || !reason.trim() || !/^(0|[1-9]\d{0,11})(\.\d{1,2})?$/.test(amount.trim()) || Number(amount)<=0} onClick={submit}>预览{label}</Button>
    </> : <>
      <p className="font-medium">本次{label} {preview.amount} · 可{label}上限 {preview.limit}</p>
      <p>原因 · {preview.reason}</p>
      {preview.kind === "waive" ? <p>减免只减少未清欠额，钱包余额不变。</p>
        : <p>钱包余额 {preview.balance} · 冻结 {preview.frozen} {preview.protected && " · 其他受保护余额 " + preview.protected}</p>}
      {preview.usage_cutoff && <p>用量核至 <Timestamp value={preview.usage_cutoff} /></p>}
      {preview.kind === "recover" && preview.limit === "0" && <p>尚无可安全回收的余额。请先同步用量，核对发放后的消费、冻结额和原生流水。</p>}
      {!!preview.captures?.length && <details><summary>用量凭据</summary>{preview.captures.join("、")}</details>}
      {exceeds ? <Callout tone="warn">本次金额超过可核实上限，请修改金额或补齐凭据。</Callout>
        : preview.kind === "recover" && <Checkbox label={"单独确认从原钱包扣减 " + preview.amount} checked={debit} onChange={setDebit} />}
      <div className="flex flex-wrap gap-2">
        <Button size="sm" disabled={busy} onClick={() => {setPreview(undefined); setDebit(false);}}>修改</Button>
        <Button size="sm" variant="primary" disabled={busy || exceeds || (preview.kind === "recover" && !debit)} onClick={submit}>确认{label}</Button>
      </div>
    </>}
    {error && <p role="alert" className="text-bad">{error}</p>}
  </div>;
}

function LineAmounts({ line: l }: { line: Line }) {
  const values = [["应得",l.gross],["合格消费",l.spent],["已用预发",l.advance_spent],["抵扣",l.offset],
    [l.phase === "reclaim" ? "应回收" : "应发",l.expected],["原实发",l.actual],["已回收",l.recovered],
    ["本金",l.principal],["已抵",l.paid],["原差额",l.phase === "debt" ? undefined : l.difference],
    [l.phase === "debt" ? "已减免" : "已处理",l.difference !== undefined ? l.handled : undefined],
    [l.phase === "debt" ? "未清欠额" : "剩余差额",l.remaining]];
  return <dl className="grid grid-cols-2 gap-2 sm:grid-cols-4">
    {values.map(([name,value]) => value !== undefined && <div key={name}><dt className="text-xs text-muted">{name}</dt><dd className="font-medium tabular-nums">{value}</dd></div>)}
  </dl>;
}

export function WalletReconciliation({ initial, close, changed }: {
  initial: { record?: string; pool_id: string; participant_id: string; start_at: string; end_at: string }; close: () => void; changed: () => void;
}) {
  const { isAdmin } = useApp();
  const { pools } = usePoolData(false);
  const [form,setForm] = useState(initial), [query,setQuery] = useState({ ...initial, after: "", limit: 20 });
  const [page,setPage] = useState<WalletHistoryPage>(), [error,setError] = useState(""), [notice,setNotice] = useState("");
  const [revision,reload] = useState(0);
  const valid = historyQuery.safeParse({ ...form, after: "", limit: 20 }).success;
  useEffect(() => {
    if (!isAdmin) return;
    const abort = new AbortController();
    setPage(undefined); setError("");
    client().history(query, { signal: abort.signal }).then(result => {
      if (!abort.signal.aborted) setPage(result);
    }).catch(e => { if (!abort.signal.aborted) setError(failure(e)); });
    return () => abort.abort();
  }, [query,revision,isAdmin]);
  if (!isAdmin) return null;
  const members = new Map(pools.flatMap(p => p.participants.map(m => [m.id,m.name] as const)));
  const names = new Map(pools.map(p => [p.pool_id,p.name]));
  const accounts = new Map(pools.flatMap(p => p.accounts.map(a => [a.id,a.name] as const)));
  for (const row of page?.entries ?? []) {
    members.set(row.participant_id, row.name);
    for (const l of row.lines) if (l.pool_id && !names.has(l.pool_id)) names.set(l.pool_id,l.pool_id);
  }
  const filter = (key: "pool_id"|"participant_id", label: string, list: Map<string,string>) => {
    if (form[key] && !list.has(form[key])) list.set(form[key],form[key]);
    return <Field label={label}><Select value={form[key]} onChange={e => setForm({...form,[key]:e.target.value})}
      options={[{value:"",label:"全部"+label}, ...Array.from(list,([value,label]) => ({value,label}))]} /></Field>;
  };
  function done(message: string) { setNotice(message); reload(v => v+1); changed(); }
  return <Modal open wide title="历史对账" onClose={close}>
    <div className="space-y-3 text-[13px] [overflow-wrap:anywhere]">
      <Grid cols={2}>
        {filter("participant_id","参与者",members)}{filter("pool_id","额度池",names)}
        <DateTimeField label="记录开始（含）" value={form.start_at} onChange={start_at => setForm({...form,start_at})} />
        <DateTimeField label="记录结束（不含）" value={form.end_at} onChange={end_at => setForm({...form,end_at})} />
      </Grid>
      <details className="text-muted">
        <summary className="cursor-pointer">按历史编号筛选</summary>
        <Grid cols={2}>
          <Field label="参与者编号"><Input value={form.participant_id} onChange={e => setForm({...form,participant_id:e.target.value.trim()})}/></Field>
          <Field label="额度池编号"><Input value={form.pool_id} onChange={e => setForm({...form,pool_id:e.target.value.trim()})}/></Field>
        </Grid>
      </details>
      <div className="flex flex-wrap items-center gap-2">
        {form.record && <Button size="sm" onClick={()=>setForm({...form,record:undefined})}>移除原单筛选 {form.record}</Button>}
        <Button size="sm" disabled={!valid} onClick={() => { setQuery({...form, after:"", limit:20}); setNotice(""); }}>查询对账记录</Button>
        <span className="text-muted">{valid ? "按原合同和当期凭据核算，查询不会补发或扣款。" : "请检查筛选范围和起止时间。"}</span>
      </div>
      {notice && <Callout tone="info">{notice}</Callout>}
      {error ? <Callout tone="bad">{error}</Callout> : !page ? <p role="status">正在读取历史…</p> : !page.entries.length && <p>暂无匹配的历史记录。</p>}
      {page?.entries.map(r => <details key={r.id} open={query.record===r.id || undefined} className="rounded-lg border border-line p-3">
        <summary className="cursor-pointer">
          <span className="font-medium">{r.name} · {state[r.state]}</span> · <Timestamp value={r.at} />
          {r.net !== undefined && " · 原净变动 " + r.net}
          {r.corrected_net !== undefined && " · 纠正后已核实净变动 " + r.corrected_net}
          {r.lines.some(l => l.findings.length > 0) && <span className="ml-2 text-muted">查看差异</span>}
        </summary>
        <div className="mt-3 space-y-1 text-xs text-muted">
          <p>原记录 {r.id} · 规则 {r.version || "未留存"} · 绑定 #{r.binding}</p>
          <p>来源 {r.source_id} · 参与者 {r.participant_id}</p>
          {r.application_id && <Receipt id={r.application_id} />} {r.ledger_id && " · 原生流水 #"+r.ledger_id}
        </div>
        {r.lines.map(l => <div key={l.origin} className="mt-3 space-y-2 border-t border-line pt-3">
          <p className="font-medium">{phase[l.phase] ?? l.phase} · {names.get(l.pool_id) || "原池不明"} · {accounts.get(l.account_id) || l.account_id || "原账号不明"}</p>
          <p className="text-xs text-muted">{l.contract_id && "原合同 #"+l.contract_id+" · "}周期截止 <Timestamp value={l.period_end} /></p>
          <LineAmounts line={l} />
          {l.findings.length > 0 && <Callout tone="warn">{l.findings.map(f => finding[f] ?? f).join(" · ")}</Callout>}
          <details className="text-xs text-muted"><summary className="cursor-pointer">分账与核算凭据</summary>
            <p>{l.origin} · 池 {l.pool_id || "未知"} · 账号 {l.account_id || "未知"}</p>
            <p>{l.evidence?.join("、")}</p>
          </details>
          {l.decisions?.map(d => <p key={d.id}>{kinds[d.kind]} {d.amount} · {state[d.state]} · {d.reason} · <Timestamp value={d.at} /> · 管理员 {d.actor} · 回执 {d.id} {d.application_id && <Receipt id={d.application_id} />} {d.ledger_id && " · 流水 #"+d.ledger_id}</p>)}
          {l.action && <Correction record={r.id} line={l} done={done} />}
        </div>)}
      </details>)}
      {page && <CursorNavigation after={query.after} next={page.next_after} onChange={after => {setQuery({...query,after}); setNotice("");}} />}
    </div>
  </Modal>;
}
