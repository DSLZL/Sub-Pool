import { uiCopy } from "@/lib/glossary";
import type { TemporaryDetails, TemporaryRound } from "./temporary-actions";

const settlementNames = { pending_evidence: uiCopy.pendingReview, settled: "已结算", no_carry: "不结转", no_borrowing: "无借用", cancelled: "已取消" };
const reasonNames: Record<string, string> = { EARLY_TERMINATION: "提前结束", NO_NEW_CARRY_RIGHTS: "无新增权益", ORIGINAL_PERIOD_TAIL_UNVERIFIED: "期末消费未知", IMMEDIATE_NEXT_PERIOD_UNVERIFIED: "下一周期未知", FROZEN_SOURCE_CHANGED: "来源变更待核对", FROZEN_IDENTITY_OR_CONTRACT_CHANGED: "绑定或合同变更", SETTLEMENT_LEDGER_CHANGED: "台账已变", FROZEN_ATTRIBUTION_OR_PRICE_CHANGED: "归属或计价待核对", scenario: "消费与权益已核对", no_borrowing: "无需结转" };

export function temporaryDetailRows(details: TemporaryDetails | null) {
  return details ? temporarySettlementRows(details.round, details.settlements) : [];
}

function temporarySettlementRows(round: TemporaryRound, settlements: TemporaryDetails["settlements"]) {
  return round.scope.accounts.flatMap(account => {
    const settlement = settlements.find(row => row.account_id === account.account_id);
    return account.members.map(member => ({
      key: `${round.id}:${account.account_id}:${member.participant_id}`, round: round.id, accountID: account.account_id, participantID: member.participant_id,
      account: `#${account.upstream_id}`, period: account.settlement_period,
      member: `#${member.user_id}`,
      spent: settlement?.round_spent[member.participant_id] ?? "未记录",
      periodSpent: settlement?.period_spent[member.participant_id] ?? "未记录",
      closedThrough: settlement?.closed_through ?? null,
      nextPeriod: settlement?.next_period ?? null,
      adjustment: settlement?.state === "settled" ? `${settlement.adjustments[member.participant_id] ?? "未记录"} 钱包 USD` : settlement && settlement.state !== "pending_evidence" ? "不新增结转" : uiCopy.pendingReview,
      state: settlement ? settlementNames[settlement.state] : round.exit ? uiCopy.pendingReview : "本轮进行中",
      reason: settlement ? reasonNames[settlement.reason] ?? "结算待核对" : round.exit ? "暂无处理记录" : "退出后逐项核对",
    }));
  });
}
