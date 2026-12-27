import { ManualIssuanceButton } from "@/components/manual-issuance";
import { AllowanceButton } from "@/components/allowances";
import { glossary, uiCopy } from "@/lib/glossary";
import { Pencil, Trash2, UserMinus } from "lucide-react";
import { Badge, Button, Card, Empty, Input, Mono, Table } from "@/components/ui";
import { CursorNavigation } from "@/components/cursor-navigation";
import type { PoolsConsole } from "./use-pools-console";

export function ParticipantsTab({ view }: { view: PoolsConsole["participantList"] }) {
  const { participantPage, isAdmin, members, pending, opening, blocked, exitAttempt, deleteAttempt, openMember, openExit, openDelete } = view;
  const shares = participantPage.pool_shares ?? [];

  return (
    <Card pad={false}>
      <div className="px-4 py-3">
        <Input className="w-56" aria-label="搜索参与者" placeholder="搜索参与者" maxLength={128} value={participantPage.search}
          disabled={opening || pending || blocked} onChange={event => participantPage.changeSearch(event.target.value)} />
      </div>
      {!participantPage.ready ? <Empty title={participantPage.error ? uiCopy.readFailed : uiCopy.loading} /> : <Table
        rows={members}
        rowKey={(m) => m.id}
        cols={[
          { key: "n", label: uiCopy.participant, render: (m) => <div><div className="font-medium">{m.name}</div><div className="text-[12px] text-muted">{m.notes ?? "—"}</div></div> },
          { key: "u", label: `绑定 ${glossary.sub2api} 用户`, render: (m) => <div><Mono>{m.binding.upstream_user_id}</Mono><div className="text-[12px] text-muted">{m.binding.identity?.email ?? "详情缺失"}{m.source_current ? "" : " · 连接已变"}</div></div> },
          { key: "c", label: "联系邮箱", render: (m) => m.contact || <span className="text-faint">{m.contact === null ? "未提供" : "未填写"}</span> },
          {
            key: "p",
            label: "所在池",
            render: (m) => (
              <div className="flex flex-wrap gap-1">
                {shares.filter(share => share.participant_id === m.id).map(share => (
                  <Badge key={share.pool_id}>{share.pool_name} {share.share_percent}%</Badge>
                ))}
              </div>
            ),
          },
          { key: "s", label: uiCopy.status, render: (m) => <Badge tone={m.enabled ? "ok" : "muted"} dot>{m.enabled ? "活跃" : "已停用"}</Badge> },
          {
            key: "a",
            label: "",
            render: (m) =>
              isAdmin && (
                <div className="flex justify-end gap-1">
                  <ManualIssuanceButton memberID={m.id} />
                  <AllowanceButton memberID={m.id} />
                  <Button size="sm" variant="ghost" disabled={pending || opening || blocked} onClick={() => void openMember(m)} aria-label="编辑">
                    <Pencil size={13} />
                  </Button>
                  {(m.enabled || shares.some(share => share.participant_id === m.id)) && (
                    <Button size="sm" variant="ghost" disabled={pending || opening || blocked && !exitAttempt} onClick={() => void openExit(m)} aria-label="退出">
                      <UserMinus size={13} />
                    </Button>
                  )}
                  <Button size="sm" variant="ghost" disabled={pending || opening || blocked && !deleteAttempt} onClick={() => void openDelete(m)} aria-label="删除参与者">
                    <Trash2 size={13} />
                  </Button>
                </div>
              ),
          },
        ]}
      />}
      <CursorNavigation after={participantPage.after} next={participantPage.next_after} onChange={participantPage.changePage} disabled={opening || pending || blocked} />
    </Card>
  );
}
