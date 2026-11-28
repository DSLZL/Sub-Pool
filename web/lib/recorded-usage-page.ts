import type { createParticipantsClient } from "@sub-pool/contracts/client";
import { usageNanos } from "@sub-pool/contracts/usage";
import { UsageReadError, type UsageData, type UsageWindow } from "./usage-data";
import { RecordedSelectionError } from "./pools-data";

type UsageReader = ReturnType<typeof createParticipantsClient>["recorded"];
export type UsageCursor = { after: string; basis: string };
export type RecordedUsagePage = Omit<UsageData, "byParticipant"> & {
  basis: string;
  byParticipant: Record<string, Pick<NonNullable<UsageData["view"]>, "summary" | "buckets">>;
};

export function verifyRecordedUsageWindow(view: UsageData["view"], window: UsageWindow,
  settings: { timezone: string; revision: string; authority: string }) {
  if (view && (view.history?.timezone !== settings.timezone || view.history?.settings_revision !== settings.revision ||
    view.history?.authority_revision !== settings.authority || usageNanos(view.query_start_at ?? "") !== usageNanos(window.start_at) ||
    usageNanos(view.query_end_at ?? "") !== usageNanos(window.end_at))) {
    throw new UsageReadError("Recorded usage scope changed");
  }
}

export async function readRecordedUsagePage(
  read: UsageReader, accounts: { id: string }[], window: UsageWindow,
  settings: { timezone: string; revision: string; authority: string },
  participant: string, cursor: UsageCursor | null, signal: AbortSignal,
  { limit = 100, breakdown, fallbackLatest }: { limit?: 0 | 100; breakdown?: "summary" | "day"; fallbackLatest?: boolean } = {},
): Promise<RecordedUsagePage> {
  const account_ids = accounts.map(account => account.id);
  if (account_ids.length > 20) throw new RecordedSelectionError("最多选 20 个账号。");
  if (account_ids.length === 0) return { view: null, records: [], byParticipant: {}, missingAccounts: [], basis: "" };
  const response = await read({ account_ids, ...window, grain: "day", model: "", api_key_id: "", participant_id: participant,
    after: cursor?.after ?? "0", basis: cursor?.basis ?? "", limit,
    ...(breakdown ? { participant_breakdown: breakdown } : {}), ...(fallbackLatest ? { fallback_latest: true } : {}),
  }, { signal });
  if (cursor && response.basis !== cursor.basis) throw new UsageReadError("Recorded usage pagination basis changed");
  if (response.selection && !fallbackLatest) throw new UsageReadError("Unexpected recorded usage fallback");
  if (response.selection === "choose_window") throw new RecordedSelectionError("选择时段。");
  const view = response.view, selections = view?.history?.selections ?? [];
  const covered = new Set([...selections.map(item => item.account_id), ...response.missing_accounts]);
  if (covered.size !== account_ids.length || account_ids.some(id => !covered.has(id)) ||
    participant && (view?.groups.some(group => group.participant_id !== participant) || view?.records.some(record => record.attribution.participant_id !== participant))) {
    throw new UsageReadError("Recorded usage scope changed");
  }
  verifyRecordedUsageWindow(view, response.selection === "latest" && view
    ? { start_at: view.start_at, end_at: view.end_at } : window, settings);
  const breakdownRows = response.participant_breakdown;
  if (breakdown && (!breakdownRows || breakdownRows.some(item => (breakdown === "day") !== (item.buckets !== undefined)))) {
    throw new UsageReadError("Recorded usage participant breakdown changed");
  }
  const byParticipant = Object.fromEntries((breakdownRows ?? []).map(item => [item.participant_id, { summary: item.summary, buckets: item.buckets ?? [] }]));
  return { view, records: view?.records ?? [], byParticipant, missingAccounts: response.missing_accounts, basis: response.basis };
}
