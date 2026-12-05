import type { AttributedUsage, UsageHistory } from "@sub-pool/contracts/participants";
import { usageCalendar } from "@sub-pool/contracts/participants";
import { moneyText } from "./money";

export type UsageWindow = { start_at: string; end_at: string };
export type UsageData = { view: UsageHistory | null; records: UsageHistory["records"]; byParticipant: Record<string, UsageHistory>; missingAccounts: string[] };
export class UsageReadError extends Error {}

export function usageWindow(days: 7 | 14, now = new Date(), timezone = "UTC"): UsageWindow {
  const calendar = usageCalendar(timezone), start = new Date(`${calendar.day(now)}T00:00:00Z`);
  start.setUTCDate(start.getUTCDate() - days + 1);
  return { start_at: calendar.boundary(start.toISOString().slice(0, 10)), end_at: now.toISOString() };
}

export function millionTokens(value: string | null | undefined) {
  if (value == null) return null;
  if (!/^\d+$/.test(value)) throw new Error("Invalid token count");
  const padded = value.padStart(7, "0"), fraction = padded.slice(-6).replace(/0+$/, "");
  return `${padded.slice(0, -6)}${fraction ? `.${fraction}` : ""}`;
}

export function usageDayCost(buckets: AttributedUsage["buckets"], date: string, metric: "actual_cost" | "total_cost", timezone = "UTC") {
  const calendar = usageCalendar(timezone), values = buckets.filter(bucket => calendar.day(bucket.start_at) === date).map(bucket => bucket.metrics[metric]);
  return sumUsageCost(values);
}

function sumUsageCost(values: (string | null)[] | undefined) {
  if (!values?.length) return null;
  let sum = 0n;
  for (const value of values) {
    if (value === null) return null;
    const [whole, fraction = ""] = value.split(".");
    sum += BigInt(whole + fraction.padEnd(36, "0"));
  }
  const digits = sum.toString().padStart(37, "0"), fraction = digits.slice(-36).replace(/0+$/, "");
  return moneyText(digits.slice(0, -36) + (fraction ? `.${fraction}` : ""));
}

export function usageTrend(window: UsageWindow, participants: AttributedUsage["buckets"][], timezone = "UTC") {
  if (!participants.length) return null;
  const calendar = usageCalendar(timezone);
  const costsByParticipant = participants.map(buckets => {
    const costsByDate = new Map<string, (string | null)[]>();
    for (const bucket of buckets) {
      const date = calendar.day(bucket.start_at);
      const costs = costsByDate.get(date);
      if (costs) costs.push(bucket.metrics.actual_cost);
      else costsByDate.set(date, [bucket.metrics.actual_cost]);
    }
    return costsByDate;
  });
  const dates = [
    calendar.day(window.start_at),
    calendar.day(Date.parse(window.end_at) - 1),
    ...costsByParticipant.flatMap(costs => [...costs.keys()]),
  ].sort();
  const labels: string[] = [];
  const day = new Date(`${dates[0]}T00:00:00Z`), last = dates.at(-1)!;
  for (; day.toISOString().slice(0, 10) <= last; day.setUTCDate(day.getUTCDate() + 1)) {
    const date = day.toISOString().slice(0, 10);
    if (calendar.day(calendar.boundary(date)) !== date) continue;
    labels.push(date);
  }
  const values = costsByParticipant.map(costs => labels.map(date => sumUsageCost(costs.get(date))));
  return values.some(series => series.some(value => value !== null)) ? { labels, values } : null;
}
