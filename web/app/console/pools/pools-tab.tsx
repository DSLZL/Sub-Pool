import { uiCopy } from "@/lib/glossary";
import { ManualIssuanceButton } from "@/components/manual-issuance";
import { AllowanceButton } from "@/components/allowances";
import { Pencil } from "lucide-react";
import { CHART_COLORS, ShareBar } from "@/components/charts";
import { AdminButton, Badge, Button, Card, Empty, Grid, Input } from "@/components/ui";
import { CursorNavigation } from "@/components/cursor-navigation";
import type { PoolsConsole } from "./use-pools-console";

export function PoolsTab({ view }: { view: PoolsConsole["poolList"] }) {
  const { poolData, isAdmin, pending, opening, blocked, time, openPool, openWeeklyPool } = view;
  const { pools } = poolData;

  return (
    <>
      <Input className="mb-4 w-56" aria-label="搜索额度池" placeholder="搜索额度池" maxLength={128} value={poolData.search}
        disabled={pending || opening || blocked} onChange={event => poolData.changeSearch(event.target.value)} />
      <Grid cols={2}>
        {pools.map((p) => {
          return (
            <Card
              key={p.pool_id}
              title={p.name}
              desc={`版本 v${p.revision} · 生效于 ${time(p.effective_at)}${p.enabled ? "" : " · 已停用"}${p.source_current ? "" : " · 历史来源"}`}
              actions={
                <>
                  {isAdmin && <Button size="sm" onClick={() => openWeeklyPool(p)}>周额度发放</Button>}
                  {isAdmin && p.enabled && p.source_current && <ManualIssuanceButton poolID={p.pool_id} />}
              {isAdmin && p.enabled && p.source_current && <AllowanceButton poolID={p.pool_id} />}
                  <AdminButton
                    size="sm"
                    icon={<Pencil size={13} />}
                    disabled={pending || opening || blocked}
                    onClick={() => void openPool(p)}
                  >
                    编辑额度池
                  </AdminButton>
                </>
              }
            >
              <div className="mb-3 flex flex-wrap gap-1.5">
                {p.accounts.map((a) => (
                  <Badge key={a.id} tone="brand">
                    {a.name}
                  </Badge>
                ))}
              </div>
              <ShareBar parts={p.participants.map((s, i) => ({ id: s.id, label: s.name, pct: s.share_percent, color: CHART_COLORS[i % CHART_COLORS.length] }))} unallocated={p.unallocated_percent} />
            </Card>
          );
        })}
      </Grid>
      {!poolData.ready && <Empty title={poolData.error ? uiCopy.readFailed : uiCopy.loading} />}
      {poolData.ready && !pools.length && <Empty title="暂无额度池"></Empty>}
      <CursorNavigation after={poolData.poolAfter} next={poolData.poolNext} onChange={poolData.changePoolPage} disabled={pending || opening || blocked} />
    </>
  );
}
