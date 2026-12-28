"use client";

import { useEffect, useState } from "react";
import { createTemporaryClient } from "@sub-pool/contracts/client";
import { allowanceInput, type AllowanceInput, type AllowanceRound, type AllowanceHistory } from "@sub-pool/contracts/temporary";
import { Badge, Button, Callout, Card, Checkbox, Field, Input, Modal, Select, Table, Toolbar } from "@/components/ui";
import { Timestamp } from "@/components/timestamp";
import { CursorNavigation } from "@/components/cursor-navigation";
import { useApp } from "@/lib/store";
import { connectionFailure } from "@/lib/connection-data";
import { usePoolData } from "@/lib/use-pool-data";
import { manualMembers } from "@/lib/manual-issuance";
import { ORPCError } from "@orpc/client";

const client = () => createTemporaryClient(window.location.origin);
const modes = { both: "限时且限额", timed: "仅限时", amount: "仅限额" };
const sources = { shared: "共享剩余容量", unassigned: "仅未分配额", transfer: "从成员转移", overdraft: "后续额度透支" };
const strategies = { share: "合同份额优先", arrival: "按申请顺序", demand: "按申请比例", manual: "手动指定" };
const states = { active: "生效中", pending: "待生效", review: "待核对", settling: "待结清", settled: "已结清" };
const operations = { issue: "发放", transfer: "转出", recover: "收回", return: "返还" };
const receipts = { unknown: "待核对", applied: "已确认", not_dispatched: "未派发", pending: "处理中" };
const warnings: Record<string, string> = {
  STALE_ESTIMATE: "估算已过期或样本不足，暂停自动补充。", USAGE_UNAVAILABLE: "等待核实用量。",
  INSUFFICIENT_BALANCE: "余额、冻结额或原始流水尚不支持安全扣款。", INSUFFICIENT_RESERVE: "剩余容量不足以保留安全储备。",
  PENDING_ADJUSTMENT: "正在核对原钱包操作，切勿重复发放。", BASIS_CHANGED: "请核对授权、原合同和绑定。",
  WALLET_FIELDS_UNVERIFIED: "暂时无法确认余额和冻结额。", ACCOUNT_UNAVAILABLE: "请核对来源账号的监控、身份及最近读数。",
  REFERENCE_UNAVAILABLE: "尚无可换算的钱包容量，请等待实际扣费样本。", CYCLE_UNAVAILABLE: "来源周期待核对。",
  MONITORING_DISABLED: "请先开启监控及用量采集。", WRITE_GRANT_REQUIRED: "请先授权钱包写入。",
};
const choices = (values: Record<string,string>) => Object.entries(values).map(([value,label]) => ({ value,label }));
const failure = (e: unknown) => {
  if (e instanceof ORPCError && e.defined && e.code === "WEEKLY_ISSUANCE_BLOCKED" && warnings[e.data?.reason]) return warnings[e.data.reason]!;
  const result = connectionFailure(e);
  return result.status === 409 && !result.reason ? "依据已变化，请重读原轮次或重新预览。" : result.text;
};
const hoursAfter = (start: number, hours: string) => new Date(start + Number(hours) * 3600000).toISOString();
const validHours = (hours: string) => /^\d{1,6}(\.\d{1,2})?$/.test(hours) && Number(hours) > 0;
type Entry = { poolID?: string; memberID?: string; onCreated?: (id: string) => void };

export function AllowanceButton({ label = "临时放宽", ...entry }: Entry & { label?: string }) {
  const { isAdmin, auth } = useApp();
  const [epoch,setEpoch] = useState<number>();
  if (!isAdmin) return null;
  return <>
    <Button size="sm" onClick={() => setEpoch(auth.epoch)}>{label}</Button>
    {epoch === auth.epoch && <AllowanceDialog {...entry} close={() => setEpoch(undefined)} />}
  </>;
}

function AllowanceDialog({ poolID,memberID,onCreated,close }: Entry & { close: () => void }) {
  const data = usePoolData(false);
  const pools = data.pools.filter(p => p.enabled && p.source_current && (!memberID || p.participants.some(m => m.id === memberID)));
  const [pick,setPick] = useState(poolID);
  const pool = pick === undefined && pools.length === 1 ? pools[0] : pools.find(p => p.pool_id === pick);
  const id = pool?.pool_id;
  const [reserve,setReserve] = useState<AllowanceRound["reserve"]>();
  const [reserveRead,setReserveRead] = useState(0);
  const [percent,setPercent] = useState("");
  const [selected,setSelected] = useState<string[]>(memberID ? [memberID] : []);
  const [mode,setMode] = useState<AllowanceInput["mode"]>("both");
  const [source,setSource] = useState<AllowanceInput["source"]>("shared");
  const [donor,setDonor] = useState("");
  const [strategy,setStrategy] = useState<AllowanceInput["strategy"]>("share");
  const [cross,setCross] = useState(false);
  const [hours,setHours] = useState("3");
  const [amount,setAmount] = useState("");
  const [values,setValues] = useState<Record<string,string>>({});
  const [assigned,setAssigned] = useState<Record<string,string>>({});
  const [preview,setPreview] = useState<AllowanceRound>();
  const [accept,setAccept] = useState(false), [risk,setRisk] = useState(false), [transfer,setTransfer] = useState(false);
  const [busy,setBusy] = useState(false), [error,setError] = useState(""), [created,setCreated] = useState("");
  const [search,setSearch] = useState(""), [page,setPage] = useState(0);
  const members = manualMembers(pool ? [pool] : []).filter(m => m.id !== donor);
  const filtered = members.filter(m => m.name.toLowerCase().includes(search.toLowerCase().trim()));
  const consent = preview?.capacity.some(c => c.risk);
  const selectedSet = new Set(selected);
  const reserveReady = !!id && reserve?.id === id;
  useEffect(() => {
    if (!id) return;
    const abort = new AbortController();
    client().allowanceReserve({ id }, { signal: abort.signal }).then(r => {
      if (!abort.signal.aborted) { setReserve(r); setPercent(String(r.percent)); }
    }).catch(e => { if (!abort.signal.aborted) setError(connectionFailure(e, "read").text); });
    return () => abort.abort();
  }, [id,reserveRead]);

  async function submit(action: "reserve" | "preview" | "create") {
    if (busy) return;
    setBusy(true); setError("");
    try {
      if (action === "create" && preview) {
        const row = await client().createAllowance({ id: preview.id, input: preview.input, basis: preview.basis, accept: true, transfer, risk });
        setCreated(row.id); onCreated?.(row.id);
      } else if (action === "reserve" && reserve && reserveReady) {
        const updated = await client().configureAllowance({ ...reserve, percent: Number(percent) });
        setReserve(updated); setPercent(String(updated.percent));
      } else if (pool && action === "preview") {
        const parsed = allowanceInput.safeParse({
          pool: { id, revision: pool.revision }, mode, strategy, source, donor, cross_period: cross,
          until: mode === "amount" || !validHours(hours) ? null : hoursAfter(Date.now(), hours),
          members: selected.map(key => ({ id: key, amount: values[key] || amount, assigned: strategy === "manual" ? assigned[key] : undefined })),
        });
        if (!parsed.success) { setError("请核对时长、来源和各成员的申请额。金额最多两位小数，手动指定不能超过申请额。"); return; }
        setPreview(await client().previewAllowance({ input: parsed.data }));
        setAccept(false); setTransfer(false); setRisk(false);
      }
    } catch (e) {
      setError(action === "create" ? failure(e) + " 如已提交，请按轮次号核对结果。" : failure(e));
    } finally { setBusy(false); }
  }

  return <Modal open wide title="临时放宽" onClose={() => { if (!busy) close(); }} footer={<>
    <Button disabled={busy} onClick={close}>关闭</Button>
    {!created && (preview ? <>
      <Button disabled={busy} onClick={() => { setPreview(undefined); setError(""); }}>返回修改</Button>
      <Button variant="primary" disabled={busy || !preview.lines.length || !accept || (consent && !risk) || (source === "transfer" && !transfer)} onClick={() => submit("create")}>确认放宽</Button>
    </> : <Button variant="primary" disabled={busy || !reserveReady || percent !== String(reserve?.percent) || !selected.length} onClick={() => submit("preview")}>预览放宽</Button>)}
  </>}>
    <div className="space-y-4 text-[13px]">
      {(error || data.error) && <Callout tone="bad">{error || data.error}</Callout>}
      {busy && <p role="status">正在核对…</p>}
      {created ? <Callout>已登记，到账以钱包回执为准。<a className="underline" href={"/console/temporary?allowance=" + created}>查看轮次 {created}</a></Callout>
      : preview ? <>
        <p>{pool?.name} · {modes[mode]} · {sources[source]} · {strategies[strategy]}</p>
        <AllowanceDetails round={preview} preview />
        {!preview.lines.length ? <Callout tone="warn">当前没有可释放额度。</Callout> : <>
          <Callout tone="warn">离线期间仍可能消费，恢复后按核实用量回收。{source === "shared" && "他人账面权益保留，共享容量可能提前用尽。"}</Callout>
          <Checkbox checked={accept} onChange={() => setAccept(!accept)} label="我确认上述金额、截止时间及自动回收未用额度" />
          {source === "transfer" && <Checkbox checked={transfer} onChange={() => setTransfer(!transfer)} label={"确认先扣减 " + preview.donor_name + " 的余额，收回未用部分后原路返还"} />}
          {consent && <Checkbox checked={risk} onChange={() => setRisk(!risk)} label="估算过期或样本不足，仅确认本次列出的金额，暂停自动补充" />}
        </>}
        <a className="break-all text-muted underline" href={"/console/temporary?allowance=" + preview.id}>核对轮次 {preview.id}</a>
      </> : <fieldset disabled={busy} className="space-y-4">
        <Field label="来源池"><Select options={[{ value:"",label:"选择额度池" },...pools.map(p => ({ value:p.pool_id,label:p.name }))]} value={id ?? ""} onChange={e => {
          setPick(e.target.value); setSelected(memberID ? [memberID] : []); setDonor(""); setReserve(undefined); setPage(0); setError("");
        }} /></Field>
        {data.ready && !pools.length && <Callout>没有可用的当前合同。</Callout>}
        {id && !reserveReady && error && <Button onClick={() => { setError(""); setReserveRead(n => n+1); }}>重读池储备</Button>}
        {reserveReady && <div className="flex flex-wrap items-end gap-2">
          <Field label="池安全储备（%）"><Input type="number" min={0} max={100} step={1} value={percent} onChange={e => setPercent(e.target.value)} /></Field>
          <Button disabled={percent === String(reserve?.percent) || !/^\d+$/.test(percent) || Number(percent)>100} onClick={() => submit("reserve")}>保存池储备</Button>
          <span className="text-muted">当前 {reserve?.percent}% · 仅影响后续分配</span>
        </div>}
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label="限制方式"><Select value={mode} options={choices(modes)} onChange={e => setMode(e.target.value as typeof mode)} /></Field>
          {mode !== "amount" && <Field label="放宽时长（小时）"><Input inputMode="decimal" value={hours} onChange={e => setHours(e.target.value)} /></Field>}
          <Field label="资金来源"><Select value={source} options={choices(sources)} onChange={e => { setSource(e.target.value as typeof source); setDonor(""); }} /></Field>
          {source === "transfer" && <Field label="转出方"><Select value={donor} options={[{value:"",label:"请选择"},...(pool?.participants ?? []).map(m => ({value:m.id,label:m.name}))]} onChange={e => { setDonor(e.target.value); setSelected(selected.filter(v => v !== e.target.value)); }} /></Field>}
          <Field label="容量不足时"><Select value={strategy} options={choices(strategies)} onChange={e => setStrategy(e.target.value as typeof strategy)} /></Field>
          <Field label={mode === "timed" ? "每人首批及单批上限" : "每人申请额"}><Input inputMode="decimal" placeholder="0.00" value={amount} onChange={e => setAmount(e.target.value)} /></Field>
        </div>
        <Checkbox checked={cross} onChange={() => setCross(!cross)} label="允许跨原生重置周期，未用承诺继续占用新周期预算" />
        {source === "overdraft" && <Callout tone="warn">透支实际用掉的部分会从原池、原账号后续周额度中抵扣。未用部分照常收回。</Callout>}
        <p className="text-muted">默认按各账号重置和指定截止中较早者结束。先用正常额度，普通余额校准关闭时也会回收临时余量。</p>
        <Toolbar>
          <Input aria-label="筛选放宽成员" placeholder="筛选参与者" value={search} onChange={e => { setSearch(e.target.value); setPage(0); }} />
          <Button size="sm" onClick={() => setSelected([...new Set([...selected,...filtered.map(m => m.id)])])}>{search ? "全选搜索结果" : "选择整池"}</Button>
          <Button size="sm" onClick={() => setSelected([])}>清空选择</Button>
          <span>已选 {selected.length} 人</span>
        </Toolbar>
        {filtered.slice(page*10,page*10+10).map(m => <div key={m.id} className="grid items-center gap-2 sm:grid-cols-3">
          <Checkbox label={m.name+" · "+m.pools[0]!.share+"%"} checked={selectedSet.has(m.id)} onChange={() => setSelected(selectedSet.has(m.id) ? selected.filter(v => v!==m.id) : [...selected,m.id])} />
          {selectedSet.has(m.id) && <Input aria-label={m.name+" 申请额"} placeholder={amount || "申请额"} value={values[m.id] ?? ""} onChange={e => setValues({...values,[m.id]:e.target.value})} />}
          {selectedSet.has(m.id) && strategy === "manual" && <Input aria-label={m.name+" 指定额"} placeholder="指定额" value={assigned[m.id] ?? ""} onChange={e => setAssigned({...assigned,[m.id]:e.target.value})} />}
        </div>)}
        {filtered.length>10 && <Toolbar><Button disabled={!page} onClick={() => setPage(page-1)}>上一页</Button><Button disabled={(page+1)*10>=filtered.length} onClick={() => setPage(page+1)}>下一页</Button></Toolbar>}
      </fieldset>}
    </div>
  </Modal>;
}

function AllowanceDetails({ round,preview=false }: { round: AllowanceRound; preview?: boolean }) {
  const names = new Map(round.capacity.map(c => [c.account_id,c.name]));
  return <div className="space-y-3 text-[13px]">
    <p>{round.input.until ? <>截止 <Timestamp value={round.input.until} /></> : "限额耗尽或提前结束"} · {round.input.cross_period ? "允许跨期" : "最晚至各账号重置"} · 储备 {round.reserve.percent}% · {round.input.members.length} 人申请，{new Set(round.lines.map(l => l.participant_id)).size} 人获配</p>
    {round.input.source === "overdraft" && <Callout tone="warn">仅按核实的实际消费登记欠额，下期起抵扣。减免和剩余欠额可在「历史对账」查询。</Callout>}
    {!preview && <p className="text-muted">创建时的容量依据</p>}
    {round.capacity.map(c => <p key={c.account_id} className="text-muted">
      {c.name} · 预计总量 {c.total} · 剩余 {c.remaining} · 已承诺 {c.held} · 可新增 {c.available} · 重置 <Timestamp value={c.period_end} />
      {c.risk && <span> · {warnings[c.risk]}</span>}
    </p>)}
    <Table rows={round.lines} rowKey={l => l.account_id+l.participant_id} cols={[
      {key:"member",label:"成员 / 账号",render:l => <>{l.name} · {names.get(l.account_id)}</>},
      {key:"committed",label:preview ? "本次放宽" : "承诺 / 已发",render:l => preview ? l.committed : l.committed+" / "+l.issued},
      {key:"used",label:"已用 / 已收回",render:l => l.used+" / "+l.recovered},
      {key:"unused",label:"未用 / 待返还",render:l => l.unused+" / "+l.to_return},
      {key:"return",label:round.input.source === "overdraft" ? "透支本金" : "转出 / 返还",render:l => round.input.source === "overdraft" ? l.debt : l.transferred+" / "+l.returned},
      {key:"state",label:"状态",render:l => <>{states[l.state]}{l.reason && <p>{warnings[l.reason] ?? l.reason}</p>}</>},
    ]} />
    {!preview && round.lines.map(l => <details key={l.account_id+l.participant_id}>
      <summary className="cursor-pointer">{l.name} · {names.get(l.account_id)} · 钱包回执与扣费依据</summary>
      {l.operations?.map(op => <p key={op.id}>{operations[op.kind]} {op.amount} · {receipts[op.state]} · <a className="underline" href={"/console/balances?operation="+op.application}>核对原操作 #{op.application}</a> {op.ledger && " · 原生流水 #"+op.ledger}</p>)}
      {l.cutoff && <p>用量核至 <Timestamp value={l.cutoff} /></p>}
      {l.debits?.map(d => <p key={d.id+d.operation}>扣费 #{d.id} · {d.amount} · <Timestamp value={d.at} /></p>)}
    </details>)}
  </div>;
}

export function AllowanceManager() {
  const [after,setAfter] = useState(""), [id,setID] = useState("");
  const [history,setHistory] = useState<AllowanceHistory>();
  const [round,setRound] = useState<AllowanceRound>();
  const [refresh,setRefresh] = useState(0), [hours,setHours] = useState("1");
  const [error,setError] = useState(""), [actionError,setActionError] = useState(""), [busy,setBusy] = useState(false), [ending,setEnding] = useState("");
  useEffect(() => { setID(new URLSearchParams(location.search).get("allowance") ?? ""); },[]);
  const reload = () => setRefresh(n => n+1);
  useEffect(() => {
    if (busy) return;
    const abort = new AbortController();
    const options = { signal: abort.signal };
    async function load() {
      try {
        const list = await client().listAllowances({ after,limit:25 },options);
        const key = id || list.rounds[0]?.id;
        const current = key && await client().getAllowance({id:key},options);
        if (!abort.signal.aborted) { setHistory(list); setRound(current || undefined); setError(""); if (!id && key) setID(key); }
      } catch(e) { if (!abort.signal.aborted) setError(connectionFailure(e, "read").text); }
    }
    void load();
    const timer = setTimeout(reload,10000);
    window.addEventListener("online",reload);
    return () => { abort.abort(); clearTimeout(timer); window.removeEventListener("online",reload); };
  }, [after,id,refresh,busy]);
  function select(key:string) { setID(key); setRound(undefined); setEnding(""); setActionError(""); reload(); }
  async function change(stop:boolean) {
    if (!round || busy) return;
    const key = { id:round.id, revision:round.revision };
    setBusy(true); setActionError("");
    try {
      const result = stop ? await client().endAllowance(key)
        : await client().renewAllowance({ ...key,until:hoursAfter(Date.parse(round.input.until!),hours) });
      setRound(result); setEnding("");
    } catch(e) { setActionError(failure(e)); } finally { setBusy(false); }
  }
  return <Card title="原生钱包放宽" desc="按钱包实际扣费核销，未确认的调整保留原单。" actions={<AllowanceButton label="新建放宽" onCreated={key => { setAfter(""); select(key); }} />}>
    <div className="space-y-4">
      <Toolbar>
        {history?.rounds.length ? <Field label="放宽轮次"><Select value={round?.id ?? id} options={history.rounds.map(r => ({value:r.id,label:r.name+(r.count>1?" 等 "+r.count+" 人":"")+" · "+states[r.state]+" · "+r.id}))} onChange={e => select(e.target.value)} /></Field> : null}
        <Button size="sm" onClick={reload}>重读放宽记录</Button>
      </Toolbar>
      {error && <Callout tone="warn">{error}</Callout>}
      {actionError && <Callout tone="warn">{actionError}</Callout>}
      {history && !history.rounds.length && !round && <p className="text-muted">还没有原生放宽记录。</p>}
      {round && <>
        <p className="break-all"><Badge>{states[round.state]}</Badge> {modes[round.input.mode]} · {sources[round.input.source]} {round.donor_name} · 轮次 {round.id}</p>
        <AllowanceDetails round={round} />
        {round.state==="review" && <Callout tone="warn">存在待核对操作。恢复连接后系统会按原回执复查，请勿另建重复放宽。</Callout>}
        {round.stopped && round.state!=="settled" && <Callout>已停止续发，正在核对回收及返还。</Callout>}
        {!round.stopped && round.state!=="settled" && <Toolbar>
          {round.input.until && <><Field label="续期小时数"><Input value={hours} inputMode="decimal" onChange={e => setHours(e.target.value)} /></Field>
            <Button disabled={busy || !validHours(hours) || round.state==="review" || round.state==="settling"} onClick={() => change(false)}>续期</Button></>}
          <Button disabled={busy} onClick={() => setEnding(round.id)}>提前结束</Button>
          {ending===round.id && <Button disabled={busy} onClick={() => change(true)}>确认停止续发并结清</Button>}
        </Toolbar>}
      </>}
      {history && <CursorNavigation after={after} next={history.next_after} onChange={v => { setAfter(v); select(""); }} />}
    </div>
  </Card>;
}
