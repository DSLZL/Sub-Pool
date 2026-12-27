"use client";

import { useEffect, useState } from "react";
import Link from "next/link";
import type { ManagedAccount } from "@sub-pool/contracts/accounts";
import type { OperationIssue, OperationsPage } from "@sub-pool/contracts/overview";
import { createOverviewClient } from "@sub-pool/contracts/client";
import { Badge, Button, Callout, Card, Modal, Segmented, Table } from "@/components/ui";
import { SyncReadings } from "@/components/sync-readings";
import { UsageDayCollection } from "@/components/usage-day-collection";
import { ManualIssuanceButton } from "@/components/manual-issuance";
import { operationLabel } from "@/lib/notifications-data";
import { useApp, useVisibleRead } from "@/lib/store";
import { WeeklyWalletDialog } from "./pools/weekly-wallet";

const labels: Record<string,string> = {
  eligible:"待正常发放", overdue:"已超过发放等待期", settlement:"正式发放", advance:"半额预发", detected:"首次发现",
  automatic_disabled:"自动发放已关闭", waiting_estimate:"估算样本不足", waiting_actual_cost:"缺少实际费用",
  missing:"暂无读数", stale:"读数过期", missing_day:"缺少日用量", awaiting_collection:"等待补采", usage_unavailable:"用量覆盖不足",
  usage_conflict:"用量冲突", unconfirmed:"原请求待核对", checks_paused:"核对已暂停", identity_changed:"身份待验证",
  applied:"已确认入账", recovered:"已恢复", paused:"已暂停", manual_review:"转人工核对", authority_changed:"授权已失效",
  account_unavailable:"账号不可用", expired_credit:"额度已过期", recovery_delayed:"到期未结清", cycle_conflict:"两个周期重叠",
  receipt_check:"按原请求只读核对",
  heartbeat_late:"后台心跳超时", backlog:"任务积压", NATIVE_WALLET_WRITE_UNCONFIRMED:"未查到确定回执",
  UPSTREAM_UNAVAILABLE:"上游不可用", UPSTREAM_TIMEOUT:"上游超时", RATE_LIMITED:"上游限流", waiting:"等待重试", blocked:"已阻止",
  quota:"额度", weekly:"周发放", usage:"用量", jobs:"后台任务", allowance:"临时额度", wallet:"钱包", history:"历史对账", notifications:"通知",
};
const label = (key:string) => labels[key] ?? key;

type Props = { initial?:OperationsPage; accounts:ManagedAccount[]; revision?:string|null; time:(value:string)=>string; reload:()=>void };
export function Operations({initial,accounts,revision,time,reload}:Props) {
  const { isAdmin,refreshSession } = useApp();
  const [state,setState] = useState<OperationIssue["state"]>("open");
  const [after,setAfter] = useState(""), [refresh,setRefresh] = useState(0);
  const [page,setPage] = useState(initial), [error,setError] = useState("");
  const [target,setTarget] = useState<OperationIssue>();
  const live = useVisibleRead(!target && (page || error),15000);
  const [firstRead] = useState(initial ? live : null);
  useEffect(() => {
    if (!isAdmin || firstRead===live && !refresh) return;
    const abort = new AbortController();
    createOverviewClient(window.location.origin).operations({state,after,limit:15},{signal:abort.signal}).then(value=>{
      if (abort.signal.aborted) return;
      if (value.entries.some(r=>r.state!==state)) throw new Error("unexpected incident state");
      setPage(value); setError("");
    }).catch(e=>{
      if (abort.signal.aborted) return;
      setPage(undefined); setError("异常清单暂不可用，请刷新。");
      if ([401,403].includes(e.status)) void refreshSession();
    });
    return ()=>abort.abort();
  },[after,state,isAdmin,live,firstRead,refresh,refreshSession]);
  if (!isAdmin) return null;
  const change = (next="") => { setPage(undefined); setError(""); setAfter(next); setRefresh(n=>n+1); };
  const updated = () => { reload(); setRefresh(n=>n+1); };
  function action(r:OperationIssue) {
    const account = accounts.find(a=>a.id===r.account_id && a.source_id===r.source_id);
    const link = (href:string,title:string) => <Link className="text-brand hover:underline" href={href}>{title}</Link>;
    switch(r.action) {
      case "history": return link("/console/balances?"+new URLSearchParams({history_pool:r.pool_id!,participant:r.participant_id!,record:r.record!}),"核对历史差额");
      case "receipt": return link("/console/balances?operation="+r.application_id,"只读核对原单");
      case "round": return link("/console/temporary?allowance="+r.round_id,"查看轮次及返还");
      case "jobs": return link("/console/connection?task="+encodeURIComponent(r.name),"查看后台任务");
      case "account": return link("/console/accounts?id="+(r.account_id??""),"核实账号");
      case "sync": return account && revision ? <SyncReadings accounts={[account]} revision={revision} initialAccount={account.id} reload={updated}/> : "账号待核对";
      case "usage": return account && r.start_at && r.end_at ? <Button size="sm" onClick={()=>setTarget(r)}>补采缺口</Button> : link("/console/usage","查看用量");
      case "cycle": case "calibrate": return <Button size="sm" onClick={()=>setTarget(r)}>{r.action==="cycle"?"核对周期":"查看校准依据"}</Button>;
      case "weekly": return <div className="flex flex-wrap gap-2">
        <Button size="sm" onClick={()=>setTarget(r)}>核对发放</Button>
        {state==="open" && <ManualIssuanceButton label="强制发放预览" poolID={r.pool_id} memberID={r.participant_id} onApplied={updated}/>}
      </div>;
    }
  }
  return <Card className="mt-4" title={"异常清单"+(page?.total!=null?" · "+page.total:"")}
    actions={<Segmented value={state} options={[{id:"open",label:"待处理"},{id:"waiting",label:"等待条件"},{id:"resolved",label:"处理记录"}]}
      onChange={id=>{setState(id as OperationIssue["state"]);change();}}/>}>
    {!!page?.unavailable.length && <Callout tone="warn">部分数据不可用，合计待核对。{page.unavailable.map(label).join("、")}</Callout>}
    {error ? <Callout tone="bad">{error} <Button size="sm" onClick={()=>change()}>重新读取</Button></Callout> : !page ? <p role="status">正在读取异常…</p> :
      <Table rows={page.entries} rowKey={r=>r.id} empty={page.total===null?"其余区块暂无记录":"暂无记录"} cols={[
        {key:"scope",label:"类型与范围",render:r=><div className="space-y-1 [overflow-wrap:anywhere]">
          <strong>{r.action==="history"?"历史差额":state==="waiting"?"发放条件":operationLabel[r.kind]}</strong> {r.notice && <Badge tone={state==="resolved"?"ok":"warn"}>{state==="resolved"?"恢复提醒":"站内提醒"}</Badge>}
          <div>{r.name}{r.account_id && " · "+(accounts.find(a=>a.id===r.account_id)?.name ?? r.account_id)}</div>
          {r.pool_id && <div className="text-xs text-muted">池 {r.pool_id}</div>}
          {(r.start_at || r.end_at) && <div className="text-xs text-muted">{r.start_at && time(r.start_at)}{r.end_at && " 至 "+time(r.end_at)}</div>}
        </div>},
        {key:"status",label:"原因与最近结果",render:r=><div className="text-[13px] [overflow-wrap:anywhere]">
          {label(r.reason)}{r.reason!==r.result && " · "+label(r.result)}
          {r.source_at && <p>来源 {time(r.source_at)}</p>}{r.collected_at && <p>采集 {time(r.collected_at)}</p>}
          {r.attempt_at && <p>上次尝试 {time(r.attempt_at)}</p>}{r.next_at && state!=="resolved" && <p>下次计划 {time(r.next_at)}</p>}
          <details><summary className="cursor-pointer text-brand">处理轨迹</summary>
            <p>编号 {r.id} · 来源 {r.source_id}</p>
            {r.application_id && <p>原请求 #{r.application_id}</p>}{r.record && <p>依据 {r.record}</p>}
            <p>首次 {time(r.first_at)} · 最近 {time(r.last_at)}</p>
            {r.steps.map((s,i)=><p key={i}>{time(s.at)} · {label(s.result)} {s.reference}</p>)}
          </details>
        </div>},
        {key:"action",label:"处理入口",render:action},
      ]}/>}
    {(after || page?.next_after) && <div className="mt-3 flex gap-2">
      {after && <Button size="sm" onClick={()=>change()}>返回首批</Button>}
      {page?.next_after && <Button size="sm" onClick={()=>change(page.next_after!)}>下一批</Button>}
    </div>}
    {target && (target.action==="usage" ?
      <Modal open title={"补采用量 · "+target.name} onClose={()=>setTarget(undefined)}>
        <UsageDayCollection account={accounts.find(a=>a.id===target.account_id && a.source_id===target.source_id)}
          connectionRevision={revision??null} range={{start_at:target.start_at!,end_at:target.end_at!}} onChange={updated}/>
      </Modal> : target.action==="weekly" ?
      <WeeklyWalletDialog mode="recommendation" member={{id:target.participant_id!,name:target.name}} time={time} close={()=>setTarget(undefined)} onApplied={updated}/> :
      <WeeklyWalletDialog mode="settings" pool={{id:target.pool_id!,name:target.pool_id!}} time={time} close={()=>setTarget(undefined)} onApplied={updated}/>)}
  </Card>;
}
