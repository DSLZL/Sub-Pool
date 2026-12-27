import type { ManualIssuanceItem, PoolContract } from "@sub-pool/contracts/pools";
import { amountMoneyText } from "./money";

export const manualModes = {
  advance: "提前发放后补差", gift: "额外赠送", fixed: "直接定额",
  week_extra: "仅本周追加", raise: "提高正式额度", permanent: "永久赠送",
};
export const manualSources = { amount: "明确金额", reference: "当前参考估算", previous: "上周正式额度" };
export const manualDistributions = { each: "每人定额", weighted: "总额按份额", equal: "总额平分", individual: "逐人填写", basis: "按各自依据" };

export function manualMembers(pools: PoolContract[]) {
  const members = new Map<string, { id: string; name: string; pools: { id: string; name: string; share: string }[] }>();
  for (const pool of pools) for (const member of pool.participants) {
    const row = members.get(member.id) ?? { id: member.id, name: member.name, pools: [] };
    row.pools.push({ id: pool.pool_id, name: pool.name, share: member.share_percent });
    members.set(member.id, row);
  }
  return Array.from(members.values());
}

export function currentManualItems(items: ManualIssuanceItem[]) {
  const replaced = new Set(items.map(item => item.replaces));
  return items.filter(item => !replaced.has(item.request_id));
}

export function manualTotal(values: string[]) {
  const cents = values.reduce((sum, value) => {
    const [whole, fraction = ""] = value.replace(/^-/,"").split(".");
    const amount = BigInt(whole) * 100n + BigInt(fraction.padEnd(2, "0"));
    return sum + (value.startsWith("-") ? -amount : amount);
  }, 0n);
  return (cents < 0n ? "-" : "") + amountMoneyText({ numerator: String(cents < 0n ? -cents : cents), denominator: "100" });
}

export function reclaimLimit(row: ManualIssuanceItem) {
  const limit = row.issuance?.reclaim?.amount;
  return limit && limit !== "0" ? limit : undefined;
}
