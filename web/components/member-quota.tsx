"use client";

import { useEffect, useState } from "react";
import { createWalletsClient } from "@sub-pool/contracts/client";
import type { WalletBreakdown, WalletView } from "@sub-pool/contracts/wallets";
import { useApp, useVisibleRead } from "@/lib/store";
import { connectionFailure } from "@/lib/connection-data";
import { Badge, Button, Callout, Card, KV } from "@/components/ui";

const reasons: Record<string,string> = {
  account_unavailable:"账号或来源待核实", waiting_estimate:"等待估算样本", collecting_samples:"有效样本不足", waiting_actual_cost:"实际费用待采集",
  awaiting_settlement:"等待正式发放", settled:"已正式结算", automatic_disabled:"自动正式发放已关闭", source_stale:"观测已过期",
  period_unavailable:"重置时间待核实", condition_changed:"估算条件已变化", period_changed:"等待新周期样本", waiting_latest_estimate:"估算待更新",
  below_minimum_usage:"已用比例不足 20%", unstable_estimate:"样本波动过大", cycle_conflict:"周期重叠待核实",
};
const kindLabel = {
  advance:"预发", settlement:"正式发放", fixed:"直接定额", gift:"赠送", extra:"追加", offset:"抵扣", reclaim:"回收",
  temporary_issue:"临时发放", temporary_recover:"临时回收", temporary_transfer:"临时转出", temporary_return:"转出返还", restricted:"分账依据不足",
};

export function MemberQuota({wallet,time}:{wallet:WalletView;time:(v:string)=>string}) {
  const {auth,refreshSession} = useApp();
  const [after,setAfter] = useState("");
  const [page,setPage] = useState<WalletBreakdown>(), [error,setError] = useState(false);
  const live = useVisibleRead(page || error,15000);
  const access = auth.access;
  const member = wallet.participant_id, binding = wallet.binding_id;
  useEffect(()=>{
    if (!access || !access.all_data && (!access.features.includes("balances") || !access.participant_ids.includes(member))) return;
    const abort = new AbortController();
    createWalletsClient(window.location.origin).breakdown({participant_id:member,after,limit:10},{signal:abort.signal}).then(value=>{
      if (abort.signal.aborted) return;
      if (value.participant_id!==member || value.binding_id!==binding || value.authority_revision!==access.user.revision ||
        !access.all_data && value.sources.some(r=>!access.features.includes("accounts") || !access.account_ids.includes(r.account_id))) {
        setPage(undefined); setError(true); void refreshSession(); return;
      }
      setError(false); setPage(value);
    }).catch(e=>{
      if (abort.signal.aborted) return;
      setPage(undefined); setError(true);
      if ([401,403,404].includes(connectionFailure(e).status)) void refreshSession();
    });
    return ()=>abort.abort();
  },[access,member,binding,after,live,refreshSession]);
  const navigate = (next:string) => { setPage(undefined); setError(false); setAfter(next); };
  if (error) return <Callout tone="warn">额度组成暂不可用。{after && <Button size="sm" onClick={()=>navigate("")}>返回首批</Button>}</Callout>;
  if (!page) return <p role="status">正在读取额度组成…</p>;
  return <section aria-label="额度组成" className="space-y-3 text-[13px] [overflow-wrap:anywhere]">
    <h3 className="font-semibold">额度组成</h3>
    <p className="text-muted">仅含可见账号的已归属额度。钱包读数另列，赠送和临时额度单独计算。</p>
    {!page.sources.length && <p>暂无可见的额度来源。</p>}
    {page.sources.map(r=><Card key={r.pool_id+r.account_id} title={r.pool_name+" · "+r.name}>
      <div className="space-y-3">
        <Badge tone={r.reason==="settled"?"ok":"muted"}>{reasons[r.reason]??"等待核实"}</Badge>
        <KV items={[
          ["本周应得",r.expected??"待估算"],["正常已发",r.issued??"待核实"],["已用（不含临时）",r.used??"等待用量覆盖"],
          ["正常剩余",r.remaining??"待核实"],["本周赠送",r.gift??"待核实"],["账号重置",r.reset_at?time(r.reset_at):"待观测"],
          ["额度观测",r.observed_at?time(r.observed_at):"暂无"],["用量覆盖至",r.covered_at?time(r.covered_at):"待采集"],
        ]}/>
        {r.restricted && <Callout tone="warn">部分记录缺少分账依据，暂不计算剩余。</Callout>}
        {r.temporary.map((t,i)=><div key={i} className="border-t border-line pt-2">
          <p>临时额度 · {t.active?"生效中":"已停止或待核对"}</p>
          <p>已发 {t.issued} · 已用 {t.used} · 未用 {t.remaining}</p>
          <p>临时截止 {t.end_at?time(t.end_at):"按额度结束"}</p>
          {t.cutoff && <p>用量核至 {time(t.cutoff)}</p>}
        </div>)}
      </div>
    </Card>)}
    <h3 className="font-semibold">变动明细 · {page.total}</h3>
    {page.changes.map(c=>{
      const source = page.sources.find(r=>r.account_id===c.account_id && r.pool_id===c.pool_id)!;
      return <div key={c.id} className="border-b border-line pb-2">
        <p>{kindLabel[c.kind]} {c.amount} · {source.pool_name} · {source.name}</p>
        <time dateTime={c.at} className="text-xs text-muted">{time(c.at)}</time>
      </div>;
    })}
    {after && <Button size="sm" onClick={()=>navigate("")}>返回首批变动</Button>}
    {page.next_after && <Button size="sm" onClick={()=>navigate(page.next_after!)}>下一批变动</Button>}
  </section>;
}
