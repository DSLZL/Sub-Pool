import { useState } from "react";
import { minutePlan } from "@/lib/connection-data";
import { glossary, uiCopy } from "@/lib/glossary";
import { Badge, Button, Card, Field, Grid, Input, KV, Select, Switch, Table } from "@/components/ui";
import type { ConnectionConsole } from "./use-connection-console";

const backgroundTasks = [
  ["collection", "采集"],
  ["usage", "用量"],
  ["wallet_notification", "钱包采样"],
  ["estimate", "估算"],
  ["issuance", "发放"],
] as const;

const unscheduled = { disabled: "已停用", waiting: "暂无可运行任务", unknown: "时间未知", scheduled: "时间未知" };

export function CollectionTab({ view }: { view: ConnectionConsole["collection"] }) {
  const [preview, setPreview] = useState(false);
  const plan = minutePlan(view.job);
  const {
    job, locked, setJob, saveJob, status, time, lastRun, tasks,
  } = view;
  return (
    <>
    <Grid cols={2}>
      <Card title="采集安排">
        <div className="space-y-4">
          <Switch checked={job.enabled} disabled={locked} onChange={(v) => setJob({ ...job, enabled: v })} label="定时采集" />
          <Field label="常规频率（分钟）">
            <Input type="number" min={1} max={1440} step="any" list="collection-minutes" value={job.interval} disabled={locked} onChange={(e) => setJob({ ...job, interval: e.target.value })} />
            <datalist id="collection-minutes">{[1, 5, 10, 15, 30, 60].map(n => <option key={n} value={n} />)}</datalist>
          </Field>
          <Switch checked={job.usageEnabled} disabled={locked} onChange={(v) => setJob({ ...job, usageEnabled: v })} label="定时采集用量" desc="按 UTC 天采集。" />
          <Field label="用量频率（分钟）">
            <Input type="number" min={1} max={1440} step="any" list="collection-minutes" disabled={locked} value={job.usageInterval} onChange={(e) => setJob({ ...job, usageInterval: e.target.value })} />
          </Field>
          <Switch checked={job.refreshOnChange} disabled={locked} onChange={(v) => setJob({ ...job, refreshOnChange: v })} label="变更后采集" />
          <Switch checked={job.boost} disabled={locked} onChange={(v) => setJob({ ...job, boost: v })} label="重置前加频" />
          <Field label="提前量（分钟）">
            <Input type="number" min={1} max={1440} disabled={locked} value={job.nearLead} onChange={(e) => setJob({ ...job, nearLead: e.target.value })} />
          </Field>
          <Field label="重置频率（分钟）">
            <Input type="number" min={1} max={1440} disabled={locked} value={job.nearInterval} onChange={(e) => setJob({ ...job, nearInterval: e.target.value })} />
          </Field>
          <Switch checked={job.staleWarnings} disabled={locked} onChange={(v) => setJob({ ...job, staleWarnings: v })} label="过期提醒" />
          <Field label="过期阈值（分钟）">
            <Input type="number" min={1} max={10080} disabled={locked} value={job.stale} onChange={(e) => setJob({ ...job, stale: e.target.value })} />
          </Field>
          {preview ? <div className="space-y-2 rounded-lg border p-3 text-sm">
            <p>常规、用量和重置频率将设为 1 分钟，过期阈值为 {plan.stale} 分钟。保留当前开关及其他编辑内容。</p>
            <Button variant="primary" disabled={locked} onClick={() => { setPreview(false); saveJob(plan); }}>应用并保存</Button>
            <Button variant="ghost" disabled={locked} onClick={() => setPreview(false)}>取消</Button>
          </div> : <div className="flex flex-wrap gap-2">
            <Button variant="primary" disabled={locked} onClick={() => saveJob()}>保存</Button>
            <Button disabled={locked} onClick={() => setPreview(true)}>预览一分钟方案</Button>
          </div>}
        </div>
      </Card>
      <Card title="当前生效">
        <KV
          cols={1}
          items={[
            ["常规 / 用量", view.policy ? `${view.policy.interval_seconds} 秒 / ${view.policy.usage_interval_seconds ?? "未知"} 秒` : "未读取"],
            [uiCopy.status, !status ? "未读取" : status.enabled ? <Badge tone="ok" dot>已启用 · 后台{status.worker_recent ? "最近在线" : uiCopy.pendingReview}</Badge> : <Badge tone="muted" dot>已暂停</Badge>],
            ["下次执行", <span key="n" className="num">{status ? status.next_scheduled_at ? `${time(status.next_scheduled_at)}（计划）` : status.enabled ? "暂无任务" : "已暂停" : "未读取"}</span>],
            ["上次成功数", <span key="s" className="num">{lastRun?.counts.succeeded ?? "暂无任务"}</span>],
            ["最近记录", lastRun ? `最近成功 ${time(status?.last_success_at)} · 最近批次 ${time(lastRun.created_at)} · ${lastRun.state} · 成功 ${lastRun.counts.succeeded} / 失败 ${lastRun.counts.failed} / 跳过 ${lastRun.counts.skipped} / 冲突 ${lastRun.counts.conflict} / 中断 ${lastRun.counts.interrupted} / 排队 ${lastRun.counts.queued} / 执行 ${lastRun.counts.running}` : "暂无任务"],
          ]}
        />
      </Card>
    </Grid>
    <Card title="后台任务状态">
      <Table rows={backgroundTasks.map(([id, name]) => ({ id, name, task: tasks?.[id] }))} rowKey={row => row.id} cols={[
          { key: "task", label: "任务", render: row => row.id===view.task ? <Badge tone="warn">{row.name} · 待核对</Badge> : row.name, className: "whitespace-nowrap" },
        { key: "last", label: "最近运行", render: ({ task }) => task ? task.last_run_at ? time(task.last_run_at) : "尚无记录" : "未读取" },
        { key: "next", label: "下次计划", render: ({ task }) => task ? task.next_run_at ? time(task.next_run_at) : unscheduled[task.state] : "未读取" },
        { key: "error", label: "最近错误", render: ({ task }) => task ? task.last_error ? <>{time(task.last_error.at)} · {task.last_error.code}</> : "暂无错误" : "未读取" },
      ]} />
    </Card>
    </>
  );
}

export function SettingsTab({ view }: { view: ConnectionConsole["settings"] }) {
  const {
    tz, locked, setTz, settings, saveTimezone,
  } = view;
  return (
    <Card title="统计时区" desc={`显示与统计使用 ${glossary.sub2api} 重置时间。`} className="max-w-xl">
      <div className="space-y-4">
        <Field label="时区">
          <Select value={tz} disabled={locked} onChange={(e) => setTz(e.target.value)} options={[...new Set([...(settings ? [settings.timezone] : []), "Asia/Shanghai", "Asia/Tokyo", "UTC", "Europe/Berlin", "America/Los_Angeles"])]} />
        </Field>
        <Button variant="primary" disabled={locked} onClick={saveTimezone}>
          保存
        </Button>
      </div>
    </Card>
  );
}
