import { oc } from "@orpc/contract";
import { z } from "zod";
import { authErrorData, timestamp } from "./auth";
import { objectID, revision, count } from "./users";
import { participant } from "./participants";
import { usageNanos } from "./usage";

export const walletsVersion = "wallets-v4";
const simulation = z.strictObject({ protocol: z.literal("sub-pool-simulator-v1"), environment: z.literal("simulated"), epoch: objectID });
const amount = z.strictObject({ numerator: z.string().regex(/^(0|[1-9][0-9]{0,255})$/), denominator: z.string().regex(/^[1-9][0-9]{0,255}$/) });
const money = z.string().regex(/^(0|[1-9][0-9]{0,15})(\.[0-9]{1,8})?$/);
function walletMoneyEqual(left: string, right: string) {
  const units = (value: string) => { const [whole, fraction = ""] = value.split("."); return BigInt(whole + fraction.padEnd(8, "0")); };
  return money.safeParse(left).success && money.safeParse(right).success && units(left) === units(right);
}
function walletTargetSum(rows: { amount: { numerator: string; denominator: string } | null }[], target: { numerator: string; denominator: string }) {
  if (!amount.safeParse(target).success || rows.some(row => !amount.safeParse(row.amount).success)) return false;
  let numerator = 0n, denominator = 1n;
  for (const row of rows) {
    if (!row.amount) return false;
    const next = BigInt(row.amount.denominator);
    numerator = numerator * next + BigInt(row.amount.numerator) * denominator; denominator *= next;
    let a = numerator, b = denominator;
    while (b !== 0n) [a, b] = [b, a % b];
    numerator /= a; denominator /= a;
  }
  return numerator * BigInt(target.denominator) === BigInt(target.numerator) * denominator;
}
const simulationScope = simulation.extend({
  user_id: revision, balance: money, frozen_balance: money, wallet_version: revision, ledger_revision: revision,
  closed_through: timestamp, pending_requests: count, source_account_ids: z.array(revision).max(10_000).refine(values => new Set(values).size === values.length),
  scope_complete: z.boolean(), billing_type: z.enum(["standard_wallet", "unqualified"]), ledger_closed: z.boolean(),
}).strict();
const decimal = z.string().max(76).regex(/^-?(0|[1-9][0-9]{0,37})(\.[0-9]{1,36})?$/)
  .refine(value => !/^-0(?:\.0+)?$/.test(value));
const field = z.strictObject({
  value: decimal.nullable(), state: z.enum(["reported", "unverified", "invalid"]),
  reason: z.enum(["FIELD_NOT_RETURNED", "FIELD_PERMISSION_UNVERIFIED", "INVALID_RESPONSE", "NATIVE_FIELD_REPORTED", "SIMULATED_FIELD_REPORTED"]),
}).refine(value => (value.state === "reported") === (value.value !== null)
  && (value.state === "reported") === (["NATIVE_FIELD_REPORTED", "SIMULATED_FIELD_REPORTED"].includes(value.reason))
  && (value.state === "invalid") === (value.reason === "INVALID_RESPONSE"));
const check = z.strictObject({
  state: z.enum(["unverified", "available", "denied", "unsupported", "failed"]),
  reason: z.string().max(64).regex(/^[A-Z_]+$/),
  http_status: z.number().int().min(100).max(599).nullable(), latency_ms: z.number().int().nonnegative().nullable(),
});
const sourceLimitations = ["RETENTION_UNVERIFIED", "OFFSET_SNAPSHOT_UNVERIFIED", "WALLET_DEDUCTION_UNVERIFIED", "FULL_WALLET_OWNERSHIP_UNVERIFIED"] as const;
const usageSources = z.strictObject({
  started_at: timestamp, captured_at: timestamp, state: z.enum(["failed", "partial", "exhausted"]),
  read: check.extend({ id: z.literal("usage.read") }), pages_read: z.number().int().min(0).max(10),
  upstream_total: count.nullable(), scanned_count: count.refine(value => count.safeParse(value).success && BigInt(value) <= 1000n),
  accounts: z.array(z.strictObject({ upstream_account_id: revision, managed_account_id: objectID.nullable() })).max(1000),
  complete: z.literal(false), limitations: z.array(check.shape.reason).min(4).max(5),
}).refine(value => (usageNanos(value.captured_at) ?? 0n) >= (usageNanos(value.started_at) ?? 1n))
  .refine(value => sourceLimitations.every(reason => value.limitations.includes(reason)) && new Set(value.limitations).size === value.limitations.length)
  .refine(value => count.safeParse(value.scanned_count).success && value.accounts.every(row => revision.safeParse(row.upstream_account_id).success)
    && value.accounts.length <= BigInt(value.scanned_count) && value.accounts.every((row, i) => {
    const previous = value.accounts[i - 1];
    return previous === undefined || BigInt(row.upstream_account_id) > BigInt(previous.upstream_account_id);
  }))
  .refine(value => count.safeParse(value.scanned_count).success && (value.upstream_total === null || count.safeParse(value.upstream_total).success)
    && (value.state === "failed" ? value.pages_read === 0 && value.scanned_count === "0" && value.upstream_total === null && value.read.state !== "available"
    : value.pages_read > 0 && value.upstream_total !== null && (value.state === "exhausted"
      ? value.read.state === "available" && value.scanned_count === value.upstream_total
      : BigInt(value.scanned_count) === BigInt(value.pages_read) * 100n && BigInt(value.scanned_count) < BigInt(value.upstream_total))));
const day = z.iso.date();
const localSourceLimits = ["PUBLISHED_DAYS_ONLY", "BEFORE_BINDING_UNCOVERED", "UNCOLLECTED_DAYS_UNKNOWN", "WALLET_DEDUCTION_UNVERIFIED"] as const;
const localUsageSources = z.strictObject({
  state: z.enum(["recorded", "insufficient", "unavailable"]),
  accounts: z.array(z.strictObject({ upstream_account_id: revision, managed_account_id: objectID })),
  published_account_days: count, pending_account_days: count,
  first_day: day.nullable(), last_day: day.nullable(),
  limitations: z.array(z.enum([...localSourceLimits, "LOCAL_LOOKUP_UNAVAILABLE"])),
}).refine(value => {
  const { state, accounts, first_day: first, last_day: last, published_account_days: published, pending_account_days: pending, limitations } = value;
  if (!count.safeParse(published).success || accounts.some(row => !revision.safeParse(row.upstream_account_id).success)) return false;
  const unavailable = state === "unavailable";
  return (state === "recorded") === (accounts.length > 0)
    && (published === "0" ? first === null && last === null : first !== null && last !== null && first <= last)
    && (!unavailable || published === "0" && pending === "0")
    && accounts.length <= BigInt(published)
    && accounts.every((row, i) => {
      const previous = accounts[i - 1];
      return previous === undefined || BigInt(row.upstream_account_id) > BigInt(previous.upstream_account_id);
    })
    && localSourceLimits.every(reason => limitations.includes(reason))
    && limitations.length === localSourceLimits.length + Number(unavailable)
    && limitations.includes("LOCAL_LOOKUP_UNAVAILABLE") === unavailable;
});
export const walletRead = z.strictObject({
  id: revision, participant_id: objectID, binding_id: revision, source_id: objectID, connection_revision: revision,
  attempted_at: timestamp, participant_revision: revision, upstream_user_id: revision, read_at: timestamp.nullable(),
  balance: field, frozen_balance: field.refine(value => value.value === null || !value.value.startsWith("-")),
  read: check.extend({ id: z.literal("users.read") }), field_authority: check.extend({ id: z.literal("users.balance.read") }),
  unit: z.enum(["native_wallet", "simulated_wallet_usd"]), usage_sources: usageSources.optional(), local_usage_sources: localUsageSources.optional(),
  simulation: simulation.optional(), simulation_scope: simulationScope.optional(),
}).refine(value => (value.read_at !== null) === (value.read.state === "available"))
  .refine(value => value.read_at === null || (usageNanos(value.read_at) ?? 0n) >= (usageNanos(value.attempted_at) ?? 1n))
  .refine(value => value.balance.value === null && value.frozen_balance.value === null || value.read.state === "available" && value.field_authority.state === "available")
  .refine(value => value.local_usage_sources === undefined || value.unit === "native_wallet" && value.usage_sources === undefined)
  .refine(value => (value.unit === "simulated_wallet_usd") === (value.simulation !== undefined)
    && [value.balance, value.frozen_balance].every(field => field.state !== "reported" || field.reason === (value.simulation ? "SIMULATED_FIELD_REPORTED" : "NATIVE_FIELD_REPORTED"))
    && (value.simulation_scope === undefined || value.simulation !== undefined && value.simulation_scope.epoch === value.simulation.epoch
      && value.simulation_scope.user_id === value.upstream_user_id && value.read_at !== null
      && value.balance.value !== null && value.frozen_balance.value !== null && walletMoneyEqual(value.balance.value, value.simulation_scope.balance) && walletMoneyEqual(value.frozen_balance.value, value.simulation_scope.frozen_balance)
      && (usageNanos(value.simulation_scope.closed_through) ?? 1n) <= (usageNanos(value.read_at) ?? 0n)));
const estimateState = z.enum(["not_configured", "invalid_evidence", "insufficient_samples", "condition_changed", "evidence_incomplete", "non_identifying_delta", "period_unknown", "source_stale", "manual_range_unusable", "evidence_limit", "recalculation_required", "scenario"]);
const temporaryEffect = z.discriminatedUnion("state", [
  z.strictObject({ state: z.literal("ordinary") }),
  z.strictObject({ state: z.literal("active"), mode: z.enum(["carry", "no_carry"]), cap: money, deadline: timestamp }),
  z.strictObject({ state: z.literal("rights"), adjustment: z.string().regex(/^-?(0|[1-9][0-9]{0,15})(\.[0-9]{1,8})?$/).refine(value => /[1-9]/.test(value)) }),
]);
const contribution = z.strictObject({
  account_id: objectID, account_revision: revision, current_contract_id: revision.nullable(), historical_contract_head: count,
  share_percent: z.string().regex(/^(?:0|[1-9]\d?|100)(?:\.\d{1,6})?$/).refine(value => !value.startsWith("100.") || /^100\.0+$/.test(value)).nullable(),
  estimate_id: revision.nullable(), estimate_state: estimateState, observation_head: count, capture_head: count,
  state: z.enum(["evidence_incomplete", "source_unavailable", "contract_unavailable", "condition_changed", "evidence_limit", "allocation_deficit", "scenario"]), amount: amount.nullable(),
  temporary_effect: temporaryEffect.optional(), simulation: simulation.optional(), simulation_proof: z.strictObject({
    input_hash: z.string().regex(/^[a-f0-9]{64}$/), start_at: timestamp, end_at: timestamp, closed_through: timestamp, expires_at: timestamp,
    ledger_revision: revision, consumed: amount, spent: amount, remaining: amount, reserve: amount,
  }).refine(value => (usageNanos(value.start_at) ?? 1n) < (usageNanos(value.end_at) ?? 0n)
    && (usageNanos(value.end_at) ?? 1n) <= (usageNanos(value.closed_through) ?? 0n)).optional(),
}).refine(value => value.current_contract_id !== null || value.share_percent === null)
  .refine(value => value.state === "scenario" ? value.amount !== null && value.simulation !== undefined && value.estimate_state === "scenario" && value.current_contract_id !== null
    : value.amount === null && value.simulation === undefined && value.simulation_proof === undefined && value.temporary_effect === undefined)
  .refine(value => value.temporary_effect?.state !== "active" || value.simulation_proof === undefined
    || (usageNanos(value.simulation_proof.expires_at) ?? 1n) <= (usageNanos(value.temporary_effect.deadline) ?? 0n))
  .refine(value => value.simulation_proof === undefined || value.amount !== null
    && [value.amount, value.simulation_proof.spent, value.simulation_proof.consumed, value.simulation_proof.reserve, value.simulation_proof.remaining].every(value => amount.safeParse(value).success)
    && BigInt(value.simulation_proof.spent.numerator) * BigInt(value.simulation_proof.consumed.denominator) <= BigInt(value.simulation_proof.consumed.numerator) * BigInt(value.simulation_proof.spent.denominator)
    && (BigInt(value.amount.numerator) * BigInt(value.simulation_proof.reserve.denominator) + BigInt(value.simulation_proof.reserve.numerator) * BigInt(value.amount.denominator)) * BigInt(value.simulation_proof.remaining.denominator)
      <= BigInt(value.simulation_proof.remaining.numerator) * BigInt(value.amount.denominator) * BigInt(value.simulation_proof.reserve.denominator));
const limitations = ["WALLET_DEDUCTION_UNVERIFIED", "FULL_USAGE_COVERAGE_UNVERIFIED", "FULL_WALLET_OWNERSHIP_UNVERIFIED", "FREEZE_CONCURRENCY_UNVERIFIED", "NATIVE_PRECISION_UNVERIFIED", "FINANCIAL_APPLICATION_NOT_IMPLEMENTED"] as const;
export const walletRecommendation = z.strictObject({
  id: revision, participant_id: objectID, binding_id: revision, generated_at: timestamp,
  rules_version: z.literal("gate-003-rules-v1"), trigger: z.enum(["wallet_refresh", "manual_recompute", "input_change"]),
  participant_revision: revision, basis_hash: z.string().regex(/^[a-f0-9]{64}$/), expires_at: timestamp.nullable(),
  global: z.strictObject({ state: z.enum(["evidence_incomplete", "no_recorded_sources", "condition_changed", "evidence_limit", "scenario"]), source_count: z.number().int().min(0).max(10_001),
    limitations: z.array(z.enum([...limitations, "CONDITIONAL_SIMULATION_ONLY"])).min(2).max(6).refine(values => new Set(values).size === values.length), }),
  contributions: z.array(contribution).max(10_000), target: amount.nullable(), complete: z.boolean(), applicable: z.literal(false), simulation: simulation.optional(),
}).refine(value => value.global.source_count === value.contributions.length
  || value.global.state === "evidence_limit" && value.contributions.length === 0 && [501, 10_001].includes(value.global.source_count))
  .refine(value => new Set(value.contributions.map(row => row.account_id)).size === value.contributions.length)
  .refine(value => value.complete ? value.global.state === "scenario" && value.global.source_count > 0 && value.target !== null && value.simulation !== undefined && value.expires_at !== null
    && (usageNanos(value.generated_at) ?? 1n) < (usageNanos(value.expires_at) ?? 0n)
    && value.global.limitations.length === 2 && value.global.limitations.includes("CONDITIONAL_SIMULATION_ONLY") && value.global.limitations.includes("FINANCIAL_APPLICATION_NOT_IMPLEMENTED")
    && value.contributions.every(row => row.state === "scenario" && row.simulation?.epoch === value.simulation?.epoch && row.simulation_proof !== undefined) && walletTargetSum(value.contributions, value.target)
    : value.global.state !== "scenario" && value.target === null && value.simulation === undefined && value.global.limitations.length === limitations.length && limitations.every(reason => value.global.limitations.includes(reason)))
  .refine(value => value.contributions.every(row => row.simulation_proof === undefined || (usageNanos(row.simulation_proof.closed_through) ?? 1n) <= (usageNanos(value.generated_at) ?? 0n)))
  .refine(value => value.contributions.every(row => row.temporary_effect?.state !== "active" || (usageNanos(value.generated_at) ?? 1n) < (usageNanos(row.temporary_effect.deadline) ?? 0n)));
const summary = z.strictObject({
  participant_id: objectID, name: participant.shape.name, participant_revision: revision, binding_id: revision,
  source_id: objectID, upstream_user_id: revision, enabled: z.boolean(), source_current: z.boolean(),
});
const view = summary.extend({
  connection_revision: revision, checked_at: timestamp, latest_read: walletRead.nullable(), last_confirmed_read: walletRead.nullable(),
  read_references_current: z.boolean(), latest_recommendation: walletRecommendation.nullable(),
  visibility: z.enum(["all_recorded_sources", "authorized_sources"]),
}).strict().refine(value => [value.latest_read, value.last_confirmed_read, value.latest_recommendation].every(row => row === null || row.participant_id === value.participant_id && row.binding_id === value.binding_id))
  .refine(value => value.last_confirmed_read === null || value.last_confirmed_read.balance.state === "reported" && value.last_confirmed_read.frozen_balance.state === "reported"
    && value.latest_read !== null && revision.safeParse(value.last_confirmed_read.id).success && revision.safeParse(value.latest_read.id).success
    && BigInt(value.last_confirmed_read.id) <= BigInt(value.latest_read.id))
  .refine(value => !value.read_references_current || value.source_current && value.latest_read !== null && value.latest_read.connection_revision === value.connection_revision)
  .refine(value => value.visibility === "all_recorded_sources" || value.latest_recommendation === null
    && [value.latest_read, value.last_confirmed_read].every(read => read?.usage_sources === undefined && read?.local_usage_sources === undefined && read?.simulation_scope === undefined));
export const walletExpected = z.strictObject({
  participant_id: objectID, participant_revision: revision, binding_id: revision, connection_revision: revision, source_id: objectID, latest_id: count,
});
const history = z.strictObject({
  participant_id: objectID, kind: z.enum(["wallet", "recommendation"]), wallet_reads: z.array(walletRead).max(100), recommendations: z.array(walletRecommendation).max(100), next_after: revision.nullable(),
}).refine(value => value.kind === "wallet" ? value.recommendations.length === 0 : value.wallet_reads.length === 0)
  .refine(value => {
    const rows = value.kind === "wallet" ? value.wallet_reads : value.recommendations;
    return rows.every((row, index) => {
      const previous = rows[index - 1];
      return revision.safeParse(row.id).success && row.participant_id === value.participant_id && (previous === undefined || BigInt(row.id) > BigInt(previous.id));
    }) && (value.next_after === null || rows.at(-1)?.id === value.next_after);
  });
const source = {pool_id:objectID,account_id:objectID};
const quota = z.string().regex(/^(0|[1-9]\d*)(\.\d+)?$/);
const movementID = z.string().regex(/^[0-9a-f]{64}$/);
const breakdown = z.strictObject({
  participant_id:objectID,binding_id:revision,authority_revision:revision,
  sources:z.array(z.strictObject({
    ...source,pool_name:z.string(),name:z.string(),reason:z.string(),restricted:z.boolean(),
    reset_at:timestamp.optional(),observed_at:timestamp.optional(),covered_at:timestamp.optional(),
    expected:quota.optional(),issued:quota.optional(),used:quota.optional(),remaining:quota.optional(),gift:quota.optional(),
    temporary:z.array(z.strictObject({issued:quota,used:quota,remaining:quota,end_at:timestamp.optional(),cutoff:timestamp.optional(),active:z.boolean()})),
  }).refine(r=>(r.used===undefined)===(r.covered_at===undefined) && (r.remaining===undefined || !r.restricted && r.issued!==undefined && !!r.covered_at))),
  changes:z.array(z.strictObject({
    ...source,id:movementID,at:timestamp,amount:quota.optional(),
    kind:z.enum(["advance","settlement","fixed","gift","extra","offset","reclaim","temporary_issue","temporary_recover","temporary_transfer","temporary_return","restricted"]),
  }).refine(r=>(r.kind==="restricted")===(r.amount===undefined))).max(100),
  total:z.int().nonnegative(),next_after:movementID.nullable(),
}).refine(p=>{
  const sources = new Set(p.sources.map(r=>r.pool_id+"/"+r.account_id));
  return sources.size===p.sources.length && p.changes.every(r=>sources.has(r.pool_id+"/"+r.account_id)) &&
    p.total>=p.changes.length && new Set(p.changes.map(r=>r.id)).size===p.changes.length && (!p.next_after || p.next_after===p.changes.at(-1)?.id);
});
export type WalletBreakdown = z.infer<typeof breakdown>;
export const walletsOutputs = {
  breakdown,
  list: z.strictObject({ participants: z.array(summary).max(100), next_after: objectID.nullable() })
    .refine(value => value.next_after === null || value.participants.at(-1)?.participant_id === value.next_after),
  get: view, history, refresh: walletRead,
};
const base = oc.errors({
  BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData }, FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData },
  NOT_FOUND: { status: 404, data: authErrorData }, CONFLICT: { status: 409, data: authErrorData }, CONNECTION_NOT_CONFIGURED: { status: 409, data: authErrorData },
  CONNECTION_REVERIFICATION_REQUIRED: { status: 409, data: authErrorData },
  SECRET_STORAGE_UNAVAILABLE: { status: 503, data: authErrorData }, TOO_MANY_REQUESTS: { status: 429, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
});
export const walletsContract = {
  breakdown:base.route({method:"POST",path:"/api/v1/wallets/breakdown"})
    .input(z.strictObject({participant_id:objectID,after:z.union([z.literal(""),movementID]),limit:z.int().min(1).max(100)})).output(breakdown),
  list: base.route({ method: "POST", path: "/api/v1/wallets/list" }).input(z.strictObject({ after: z.union([z.literal(""), objectID]), limit: z.number().int().min(1).max(100) })).output(walletsOutputs.list),
  get: base.route({ method: "POST", path: "/api/v1/wallets/get" }).input(z.strictObject({ participant_id: objectID })).output(view),
  history: base.route({ method: "POST", path: "/api/v1/wallets/history" })
    .input(z.strictObject({ participant_id: objectID, kind: z.enum(["wallet", "recommendation"]), after: count, limit: z.number().int().min(1).max(100),
      start_at: z.union([z.literal(""), timestamp]).optional(), end_at: z.union([z.literal(""), timestamp]).optional() })).output(history),
  refresh: base.route({ method: "POST", path: "/api/v1/wallets/refresh" }).input(walletExpected).output(walletRead),
};
export type WalletView = z.infer<typeof view>;
export type WalletRead = z.infer<typeof walletRead>;
export type WalletRecommendation = z.infer<typeof walletRecommendation>;
export type WalletExpected = z.infer<typeof walletExpected>;
