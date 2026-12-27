import { oc } from "@orpc/contract";
import { z } from "zod";
import { authErrorData, timestamp } from "./auth";
import { walletWriteBlockReason } from "./connection";
import { objectID, revision } from "./users";
import { usageNanos } from "./usage";
import { quotaWindow } from "./monitoring";

export const poolsVersion = "pools-v1";
export const poolMemberLimit = 10_000;
const text = (max: number) => z.string().max(max).refine(v => new TextEncoder().encode(v).length <= max && !/[\u0000-\u001f\u007f-\u009f]/.test(v));
const name = text(512).min(1).refine(v => v.trim() === v && [...v].length <= 128);
const percentPattern = /^(?:0|[1-9][0-9]{0,2})(?:\.[0-9]{1,6})?$/;
const units = (v: string) => {
  if (!percentPattern.test(v)) return NaN;
  const [whole, fraction = ""] = v.split(".");
  return Number(whole) * 1000000 + Number(fraction.padEnd(6, "0"));
};
export const sharePercent = z.string().max(10).regex(percentPattern).refine(v => units(v) <= 100000000);
export { units as shareUnits };
const member = z.strictObject({ id: objectID, revision });
const share = z.strictObject({ id: objectID, revision, share_percent: sharePercent });
const unique = (v: { id: string }[]) => new Set(v.map(r => r.id)).size === v.length;
const fields = {
  source_id: objectID, connection_revision: revision, name, enabled: z.boolean(),
  accounts: z.array(member).min(1).max(100).refine(unique),
  participants: z.array(share).max(poolMemberLimit).refine(unique).refine(v => v.reduce((n, p) => n + units(p.share_percent), 0) <= 100000000),
};
export const poolCreateInput = z.strictObject(fields);
export const poolUpdateInput = z.strictObject({ id: objectID, revision, ...fields });
const summaryFields = {
  id: revision, pool_id: objectID, revision, name, enabled: z.boolean(), source_id: objectID, connection_revision: revision,
  effective_at: timestamp, ended_at: timestamp.nullable(), current_revision: revision.nullable(), is_current: z.boolean(),
  source_current: z.boolean(), visibility: z.enum(["all_members", "scoped_members"]),
};
const validSummary = (v: { revision: string; current_revision: string | null; is_current: boolean; ended_at: string | null; effective_at: string; visibility: string }) =>
  (v.current_revision === null || v.is_current === (v.revision === v.current_revision)) && v.is_current === (v.ended_at === null)
  && (v.current_revision === null) === (v.visibility === "scoped_members")
  && (v.ended_at === null || usageNanos(v.ended_at)! >= usageNanos(v.effective_at)!);
const poolSummary = z.strictObject(summaryFields).refine(validSummary);
const account = z.strictObject({
  id: objectID, revision, name, source_id: objectID, upstream_id: revision, identity_current: z.boolean(),
});
const participant = z.strictObject({
  id: objectID, revision, name, binding_id: revision, share_percent: sharePercent,
  enabled: z.boolean(), binding_current: z.boolean(),
});
const contractFields = {
  ...summaryFields, accounts: z.array(account).min(1).max(100).refine(unique),
  unallocated_percent: sharePercent.nullable(),
};
export const poolContract = z.strictObject({
  ...contractFields, participants: z.array(participant).max(poolMemberLimit).refine(unique),
}).refine(validSummary)
  .refine(v => v.accounts.every(a => a.source_id === v.source_id))
  .refine(v => v.visibility === "scoped_members" ? v.unallocated_percent === null && v.participants.length > 0
    : v.unallocated_percent !== null && units(v.unallocated_percent) + v.participants.reduce((n, p) => n + units(p.share_percent), 0) === 100000000);
const numericPaging = { after: z.union([z.literal("0"), revision]), limit: z.number().int().min(1).max(100) };
const base = oc.errors({
  BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData },
  FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData },
  NOT_FOUND: { status: 404, data: authErrorData }, CONFLICT: { status: 409, data: authErrorData },
  TOO_MANY_REQUESTS: { status: 429, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
});
const evidence = z.strictObject({
  upstream_id: revision, participant_id: objectID.nullable(), contract_id: revision.nullable(),
  basis: z.enum(["mapping_not_recorded", "recorded_contract", "unassigned_participant", "no_recorded_contract", "contract_member_missing"]),
}).refine(v => (v.basis === "recorded_contract") === (v.contract_id !== null) && (v.contract_id === null || v.participant_id !== null))
  .refine(v => v.basis === "mapping_not_recorded" || (v.basis === "unassigned_participant") === (v.participant_id === null));
const increasing = (a: string, b: string) => a.length < b.length || a.length === b.length && a < b;
const weeklyMoney = z.string().regex(/^(0|[1-9][0-9]{0,37})(\.[0-9]{1,8})?$/);
const weeklyBalance = z.string().refine(value => weeklyMoney.safeParse(value.replace(/^-/, "")).success);
const firstWeekCapacity = z.record(objectID, z.string().regex(/^(?:0|[1-9]\d{0,11})(?:\.\d{1,8})?$/)
  .refine(value => Number(value) > 0)).refine(value => Object.keys(value).length <= 100);
const weeklyWalletInput = z.strictObject({
  id: objectID, pool_revision: revision, revision, enabled: z.boolean(), auto_allocate: z.boolean(),
  first_week_capacity: firstWeekCapacity.optional(), calibrate_balance: z.boolean().optional(),
});
const weeklyWalletPlan = z.strictObject({
  gross: weeklyMoney, spent: weeklyMoney, opening_debt: weeklyMoney, debt: weeklyMoney,
  balance_before: weeklyBalance, target: weeklyMoney, contract_id: revision, estimate_id: revision.nullable(), share_percent: sharePercent.optional(),
});
const weeklyWalletEntryFields = {
  id: revision, participant_id: objectID, name, phase: z.enum(["advance", "settlement"]), period_end: timestamp, recorded_at: timestamp,
  application_id: revision.nullable(), state: z.enum(["pending", "unknown", "applied", "rejected", "failed"]),
};
const weeklyWalletEntry = z.strictObject({ ...weeklyWalletEntryFields, plan: weeklyWalletPlan }).refine(value => (value.phase === "settlement") === (value.plan.estimate_id !== null)
  && (value.application_id !== null || value.state === "applied"));
const groupMoney = z.string().regex(/^(?:0|[1-9]\d{0,37})(?:\.\d{1,36})?$/);
const groupBalance = z.string().regex(/^-?(?:0|[1-9]\d{0,37})(?:\.\d{1,36})?$/);
const weeklyWalletBasis = z.string().regex(/^[0-9a-f]{64}$/);
const issuanceOrigin = z.string().regex(/^(?:correction:[A-Za-z0-9_-]{21}[AQgw]|overdraft:[A-Za-z0-9_-]{21}[AQgw]:[1-9]\d*|issuance:\d+:\d+|legacy:(?:single|group):\d+(?::[0-9]+)?(?::(?:opening-debt|group-offset))?)$/);
const weeklyWalletCycle = z.strictObject({
  pool_id: objectID, account_id: objectID, period_start: timestamp, period_end: timestamp,
  anchor_end: timestamp.optional(), cycle_resolution: weeklyWalletBasis.optional(),
});
const weeklyCycleObservation = z.strictObject({ observation_id: revision, source_at: timestamp, used_percent: quotaWindow.shape.used_percent });
const weeklyWalletCycleConflict = z.strictObject({
  previous: weeklyWalletCycle, current: weeklyWalletCycle,
  previous_observation: weeklyCycleObservation.nullable(), current_observation: weeklyCycleObservation,
  reset_observation: weeklyCycleObservation.optional(),
  participant_id: objectID, previous_origin: issuanceOrigin, basis: weeklyWalletBasis,
}).refine(value => value.previous.pool_id === value.current.pool_id &&
  value.previous.account_id === value.current.account_id &&
  usageNanos(value.previous.period_start)! < usageNanos(value.previous.period_end)! &&
  usageNanos(value.current.period_start)! < usageNanos(value.current.period_end)! &&
  (!value.reset_observation || value.previous_observation !== null));
const weeklyWalletCycleInput = z.strictObject({
  pool_id: objectID, account_id: objectID, participant_id: objectID, basis: weeklyWalletBasis,
  decision: z.enum(["same_cycle", "new_cycle"]),
});
const weeklyWalletContribution = weeklyWalletCycle.extend({
  name, contract_id: revision, phase: z.enum(["unfunded", "advance", "settlement"]), estimate_id: revision.nullable(),
  share_percent: z.union([sharePercent, z.literal("")]), gross: groupMoney, spent: groupMoney,
  unallocated_percent: sharePercent.optional(),
  opening_debt: groupMoney, covered: groupMoney, used_to_cover: groupMoney, debt: groupMoney,
  remaining: groupMoney, last_formal_gross: groupMoney,
}).strict().refine(value => (value.phase === "settlement") === (value.estimate_id !== null));
const weeklyWalletGroup = z.strictObject({
  cutoff: timestamp, balance_before: groupBalance, target: groupMoney, delta: weeklyBalance,
  contributions: z.array(weeklyWalletContribution).min(1).max(500),
  closed: z.array(weeklyWalletContribution).max(500),
  offsets: z.array(z.strictObject({ from: weeklyWalletCycle, to: weeklyWalletCycle, amount: groupMoney, at: timestamp })).max(250000),
});
const weeklyWalletGroupEntry = z.strictObject({ ...weeklyWalletEntryFields, group: weeklyWalletGroup })
  .refine(value => value.application_id !== null ? value.group.delta !== "0" : value.state === "applied" && value.group.delta === "0");
const issuanceAmount = z.string().regex(/^(?:0|[1-9]\d{0,11})(?:\.\d{1,8})?$/);
const issuanceTicks = (value: string, precision = 8) => {
  if (!/^[0-9]+(?:\.[0-9]+)?$/.test(value)) return -1n;
  const [whole, fraction = ""] = value.split(".");
  return fraction.length > precision ? -1n : BigInt(whole! + fraction.padEnd(precision, "0"));
};
const signedIssuanceTicks = (value: string) => value.startsWith("-") ? -issuanceTicks(value.slice(1)) : issuanceTicks(value);
const advanceUsage = z.strictObject({
  advance_origin: issuanceOrigin, ledger_id: revision, spent: groupMoney, recovered: groupMoney,
  captures: z.array(z.string().max(128)).min(1).max(32),
});
const advanceSurplus = groupMoney.refine(amount => /[1-9]/.test(amount));
const issuanceOffset = z.strictObject({
  origin: issuanceOrigin, cycle: weeklyWalletCycle, amount: groupMoney, advance_usage: advanceUsage.optional(),
});
const issuanceUsage = z.strictObject({
  observed_at: timestamp, rows: z.number().int().positive(), unattributed_rows: z.number().int().nonnegative(), cost_issue_rows: z.number().int().nonnegative(),
}).refine(value => value.unattributed_rows <= value.rows && value.cost_issue_rows <= value.rows);
const manualMode = z.enum(["advance", "gift", "fixed", "week_extra", "raise", "permanent"]);
const issuanceContribution = weeklyWalletCycle.extend({
  manual_mode: manualMode.optional(),
  name, phase: weeklyWalletEntryFields.phase, contract_id: revision, estimate_id: revision.nullable(), share_percent: sharePercent,
  gross: groupMoney, prior_issued: groupMoney, amount: issuanceAmount, debt: groupMoney, tail: groupMoney, advance_origin: issuanceOrigin.optional(),
  advance_surplus: advanceSurplus.optional(),
  offsets: z.array(issuanceOffset),
  usage: issuanceUsage.optional(),
  settlement: z.strictObject({
    cutoff: timestamp, spent: groupMoney, advance_spent: groupMoney, advance_remaining: groupMoney, historical_offset: groupMoney,
  }).optional(),
}).strict().refine(value => usageNanos(value.period_start)! < usageNanos(value.period_end)!
  && (value.manual_mode ? value.estimate_id === null && (value.phase === "settlement") === (value.manual_mode === "fixed")
    : (value.phase === "settlement") === (value.estimate_id !== null))
  && (value.advance_origin === undefined ? value.prior_issued === "0" : value.phase === "settlement")
  && (!value.settlement || value.phase === "settlement"
    && usageNanos(value.period_start)! < usageNanos(value.settlement.cutoff)!
    && usageNanos(value.settlement.cutoff)! < usageNanos(value.period_end)!
    && issuanceTicks(value.settlement.spent, 36) >= issuanceTicks(value.settlement.advance_spent, 36)
    && issuanceTicks(value.prior_issued, 36) === issuanceTicks(value.settlement.advance_spent, 36) + issuanceTicks(value.settlement.advance_remaining, 36))
  && (value.advance_surplus === undefined || value.advance_origin !== undefined && issuanceTicks(value.amount) === 0n));
const weeklyProtectedCycle = weeklyWalletCycle.extend({
  name, issued: groupMoney, spent: groupMoney, usage_cutoff: timestamp, captures: z.array(z.string().max(128)).max(32), complete: z.boolean(),
}).strict();
const weeklyReclaimCredit = issuanceOffset.pick({ origin: true, cycle: true }).extend({
  issued: groupMoney, spent: groupMoney, recovered: groupMoney, limit: groupMoney,
  advance_surplus: advanceSurplus.optional(),
  ledger_id: revision.optional(), captures: z.array(z.string().max(128)).max(32), complete: z.boolean(),
}).strict();
const weeklyReclaim = z.strictObject({
  balance_before: weeklyBalance, protected: groupMoney, amount: weeklyMoney, usage_cutoff: timestamp,
  cycles: z.array(weeklyProtectedCycle).max(500), debt_evidence: z.array(weeklyProtectedCycle).optional(),
  deferred_debt: groupMoney.optional(), confirmed_limit: weeklyMoney.optional(),
  expired: z.array(weeklyWalletCycle).max(500).optional(), pools: z.array(objectID).min(1).max(500),
  repayments: z.array(issuanceOffset).optional(), recoveries: z.array(issuanceOffset).optional(),
  credits: z.array(weeklyReclaimCredit).optional(), conservative: z.boolean(), unverified_credits: z.boolean().optional(),
});
const weeklyIssuance = z.strictObject({
  amount: issuanceAmount, balance: groupBalance.nullable(), frozen: groupMoney.nullable(), outstanding_debt: groupMoney,
  contributions: z.array(issuanceContribution).max(500),
  reclaim: weeklyReclaim.optional(), target: weeklyBalance.optional(), delta: weeklyBalance.optional(),
}).refine(value => issuanceTicks(value.amount) === value.contributions.reduce((sum, item) => sum + issuanceTicks(item.amount), 0n)
  && new Set(value.contributions.map(item => item.pool_id + ":" + item.account_id)).size === value.contributions.length
  && (value.reclaim === undefined
    ? value.contributions.length > 0 && value.target === undefined && value.delta === undefined
    : value.target !== undefined && value.delta !== undefined && value.balance !== null && value.frozen !== null
      && issuanceTicks(value.amount) - issuanceTicks(value.reclaim.amount) === signedIssuanceTicks(value.delta)
      && signedIssuanceTicks(value.reclaim.balance_before) + signedIssuanceTicks(value.delta) === signedIssuanceTicks(value.target)));
const centIssuance = weeklyIssuance.refine(value =>
  [value.amount, ...value.contributions.map(item => item.amount)].every(amount => !/\.\d{3}/.test(amount)));
const issuanceEnd = (value: { period_end: string; issuance: z.infer<typeof weeklyIssuance> }) =>
  value.issuance.contributions.length === 0 || (value.issuance.contributions.some(item => item.period_end === value.period_end)
    && value.issuance.contributions.every(item => usageNanos(item.period_end)! <= usageNanos(value.period_end)!));
const weeklyIssuanceEntry = z.strictObject({ ...weeklyWalletEntryFields, phase: z.enum(["advance", "settlement", "reclaim"]), issuance: weeklyIssuance, usage_revised: z.boolean().optional() })
  .refine(value => value.application_id !== null ? signedIssuanceTicks(value.issuance.delta ?? value.issuance.amount) !== 0n
    : value.state === "applied" && signedIssuanceTicks(value.issuance.delta ?? value.issuance.amount) === 0n)
  .refine(value => (value.phase === "reclaim") === (value.issuance.contributions.length === 0))
  .refine(value => (value.phase === "settlement") === value.issuance.contributions.some(item => item.phase === "settlement"))
  .refine(issuanceEnd);
const weeklyWallet = z.strictObject({
  pool_id: objectID, pool_revision: revision, revision, enabled: z.boolean(), auto_allocate: z.boolean(),
  calibrate_balance: z.boolean().optional(),
  state: z.enum(["unavailable", "disabled", "paused", "enabled"]), entries: z.array(weeklyWalletEntry).max(100),
  groups: z.array(weeklyWalletGroupEntry).max(100).optional(),
  issuances: z.array(weeklyIssuanceEntry).max(100).optional(),
  first_week_capacity: firstWeekCapacity.optional(),
  cycle_conflicts: z.array(weeklyWalletCycleConflict).max(500).optional(),
}).refine(value => (value.enabled || value.auto_allocate || value.calibrate_balance === true) === (value.state === "enabled" || value.state === "paused")
  && value.entries.every((item, i) => i === 0 || increasing(item.id, value.entries[i - 1]!.id)));
const reclaimConfirmation = z.string().regex(/^[A-Za-z0-9_-]{1,1024}$/);
const weeklyWalletProposalFields = {
  basis: weeklyWalletBasis.nullable(), period_end: timestamp, delta: weeklyBalance,
  blocked_reason: walletWriteBlockReason.optional(),
};
const weeklyWalletIssue = z.strictObject({
  pool_id: objectID, account_id: z.union([objectID, z.literal("")]),
  reason: z.enum(["account_unavailable", "waiting_estimate", "waiting_actual_cost", "contract_changed", "usage_unavailable", "usage_conflict", "balance_mismatch", "amount_precision_unverified", "legacy_credit_unverified", "cycle_conflict"]),
  usage: issuanceUsage.optional(), cycle_conflict: weeklyWalletCycleConflict.optional(),
}).refine(value => value.cycle_conflict
  ? value.reason === "cycle_conflict" && value.cycle_conflict.current.pool_id === value.pool_id && value.cycle_conflict.current.account_id === value.account_id
  : value.reason !== "cycle_conflict");
const weeklyWalletReferenceAccount = z.strictObject({
  pool_id: objectID, account_id: objectID, name, share_percent: sharePercent.nullable(),
  amount: weeklyMoney.nullable(), basis_at: timestamp.nullable(), used_percent: quotaWindow.shape.used_percent,
  samples: z.number().int().min(0).max(3),
  reason: z.enum(["account_unavailable", "condition_changed", "source_stale", "period_unavailable", "period_changed",
    "waiting_estimate", "waiting_actual_cost", "waiting_latest_estimate", "collecting_samples", "below_minimum_usage", "unstable_estimate", "ready"]),
}).refine(row => row.amount === null
  ? row.basis_at === null && row.used_percent === null && row.samples === 0
  : row.basis_at !== null && row.used_percent !== null && row.samples > 0 && row.share_percent !== null);
const weeklyWalletReference = z.strictObject({
  amount: weeklyMoney.nullable(), accounts: z.array(weeklyWalletReferenceAccount).min(1).max(500),
  truncated: z.literal(true).optional(),
}).refine(value => new Set(value.accounts.map(row => row.pool_id + ":" + row.account_id)).size === value.accounts.length
  && (value.amount === null || !value.truncated && value.accounts.every(row => row.amount !== null)));
const weeklyWalletRecommendation = z.strictObject({
  participant_id: objectID, pool: z.strictObject({ id: objectID, name }).nullable(),
  state: z.enum(["unavailable", "waiting_estimate", "waiting_actual_cost", "balance_unavailable", "write_unavailable", "waiting_evidence", "pending", "settled", "not_due", "amount_precision_unverified", "legacy_credit_unverified", "cycle_conflict", "ready", "reclaim_ready", "stale"]),
  proposal: z.union([
    z.strictObject({ ...weeklyWalletProposalFields, plan: weeklyWalletPlan }),
    z.strictObject({ ...weeklyWalletProposalFields, group: weeklyWalletGroup }).refine(value => value.delta === value.group.delta),
    z.strictObject({ ...weeklyWalletProposalFields, issuance: centIssuance, reclaim_confirmation: reclaimConfirmation.optional() })
      .refine(value => value.delta === (value.issuance.delta ?? value.issuance.amount)
        && value.issuance.contributions.every(item => item.phase === "settlement")
        && (!value.reclaim_confirmation || value.basis !== null && issuanceTicks(value.issuance.reclaim?.amount ?? "0") > 0n))
      .refine(issuanceEnd),
  ]).nullable(),
  issues: z.array(weeklyWalletIssue).min(1).max(500).optional(),
  reference: weeklyWalletReference.optional(),
  generated_at: timestamp.nullable().optional(), recalculation_queued: z.boolean().optional(),
}).refine(value => (value.state === "ready" || value.state === "reclaim_ready") === (value.proposal !== null) && (value.state === "unavailable" || value.pool !== null)
  && (!value.proposal?.blocked_reason || value.proposal.basis === null)
  && (value.state !== "waiting_evidence" || value.issues !== undefined)
  && (value.reference === undefined || ["waiting_estimate", "waiting_actual_cost", "waiting_evidence", "cycle_conflict"].includes(value.state)
    || value.state === "ready" && value.issues?.some(issue => issue.reason === "cycle_conflict"))
  && (!value.proposal || !("plan" in value.proposal) || value.proposal.plan.estimate_id !== null && value.proposal.plan.share_percent !== undefined));
const weeklyWalletSettlement = z.union([
  weeklyWalletEntry.refine(value => value.phase === "settlement" && value.plan.share_percent !== undefined),
  weeklyWalletGroupEntry.refine(value => value.phase === "settlement"),
  weeklyIssuanceEntry.refine(value => value.issuance.contributions.every(item => item.phase === "settlement")),
]);
const weeklyWalletRecalculation = z.strictObject({ participant_id: objectID, requested_at: timestamp });
const weeklyWalletCalibrationPreview = z.strictObject({
  pool_id: objectID, pool_revision: revision,
  rows: z.array(z.strictObject({
    participant_id: objectID, name, state: z.enum(["ready", "conservative", "pending", "unavailable"]),
    balance_before: weeklyBalance.nullable(), protected: groupMoney.nullable(), reclaim: weeklyMoney.nullable(), target: weeklyBalance.nullable(),
    read_at: timestamp.nullable(),
  }).refine(row => row.state !== "ready" && row.state !== "conservative" ||
    row.balance_before !== null && row.protected !== null && row.reclaim !== null && row.target !== null && row.read_at !== null)).max(100),
  next_after: objectID.nullable(),
}).refine(value => value.next_after === null || value.next_after === value.rows.at(-1)?.participant_id);
export const poolsOutputs = {
  weeklyWalletCycleInput,
  weeklyWalletRecalculation,
  weeklyWalletCalibrationPreview,
  contract: poolContract,
  members: z.strictObject({
    ...contractFields, participants: z.array(participant).max(100).refine(unique), next_after: objectID.nullable(), scope_revision: revision,
  }).refine(validSummary)
    .refine(v => v.accounts.every(a => a.source_id === v.source_id))
    .refine(v => (v.unallocated_percent === null) === (v.visibility === "scoped_members"))
    .refine(v => v.next_after === null || v.participants.at(-1)?.id === v.next_after),
  weeklyWallet,
  weeklyWalletCycleConflict,
  weeklyWalletRecommendation,
  weeklyWalletSettlement,
  list: z.strictObject({ pools: z.array(poolSummary).max(100), next_after: objectID.nullable() })
    .refine(v => v.next_after === null || v.pools.at(-1)?.pool_id === v.next_after),
  history: z.strictObject({ contracts: z.array(poolSummary).max(100), next_after: revision.nullable() })
    .refine(v => v.contracts.every((c, i) => i === 0 || increasing(v.contracts[i - 1]!.id, c.id)))
    .refine(v => v.next_after === null || v.contracts.at(-1)?.id === v.next_after),
  evidence: z.strictObject({ capture_id: revision, records: z.array(evidence).max(100), next_after: revision.nullable() })
    .refine(v => v.records.every((r, i) => i === 0 || increasing(v.records[i - 1]!.upstream_id, r.upstream_id)))
    .refine(v => v.next_after === null || v.records.at(-1)?.upstream_id === v.next_after),
};
export const weeklyWalletApplyErrors = {
  WEEKLY_ISSUANCE_BLOCKED: { status: 409, data: authErrorData.extend({
    reason: walletWriteBlockReason.exclude(["UPSTREAM_BUSY", "WRITE_PREFLIGHT_REQUIRED", "WRITE_PREFLIGHT_STALE", "SECRET_STORAGE_UNAVAILABLE"]),
  }) },
  WEEKLY_ISSUANCE_UNAVAILABLE: { status: 503, data: authErrorData.extend({ reason: z.literal("UPSTREAM_BUSY") }) },
};

export const weeklyWalletRecalculationErrors = {
  RECALCULATION_UNAVAILABLE: { status: 409, data: authErrorData.extend({
    reason: walletWriteBlockReason.extract([
      "MONITORING_DISABLED", "CONNECTION_NOT_CONFIGURED", "CONNECTION_REVERIFICATION_REQUIRED",
      "SECRET_STORAGE_UNAVAILABLE", "PARTICIPANT_OR_POOL_UNAVAILABLE",
    ]),
  }) },
};

const manualAmount = z.string().regex(/^(?:0|[1-9]\d{0,11})(?:\.\d{1,2})?$/).refine(v => Number(v) > 0);
const manualTerms = {
  mode: manualMode, source: z.enum(["amount", "reference", "previous"]),
  distribution: z.enum(["each", "weighted", "equal", "individual", "basis"]),
  split: z.enum(["single", "weighted", "custom", "basis"]), note: text(512),
};
const manualPart = z.strictObject({ id: objectID, amount: manualAmount });
export const manualIssuanceInput = z.strictObject({
  ...manualTerms, amount: manualAmount.optional(),
  pools: z.array(z.strictObject({ id: objectID, revision, accounts: z.array(objectID).min(1).max(100)
    .refine(ids => new Set(ids).size === ids.length) })).min(1).max(500).refine(unique),
  members: z.array(z.strictObject({ id: objectID, amount: manualAmount.optional(),
    splits: z.array(manualPart).min(1).max(500).refine(unique).optional() })).min(1).max(poolMemberLimit).refine(unique),
}).refine(v => {
  const explicit = v.source === "amount", individual = v.distribution === "individual";
  const pools = new Set(v.pools.map(p => p.id));
  return (v.distribution !== "basis") === explicit && (v.split !== "basis") === explicit
    && (v.split !== "single" || pools.size === 1)
    && (v.amount !== undefined) === (explicit && !individual)
    && v.members.every(m => (m.amount !== undefined) === individual && (m.splits !== undefined) === (v.split === "custom")
      && (!m.splits || m.splits.every(s => pools.has(s.id)) &&
        (!individual && v.distribution !== "each" || m.splits.reduce((sum, s) => sum + issuanceTicks(s.amount), 0n) === issuanceTicks(m.amount ?? v.amount ?? "0"))));
});
const manualLine = weeklyWalletCycle.extend({
  name, pool_name: name, share_percent: sharePercent, amount: groupMoney, spent: groupMoney.nullable(),
  reference: groupMoney.nullable(), reference_at: timestamp.nullable(), confidence: text(80), samples: z.number().int().nonnegative(),
  previous: groupMoney.nullable(), previous_at: timestamp.nullable(), previous_reason: text(80),
}).strict();
const manualItem = z.strictObject({
  ...manualTerms, batch_id: objectID, request_id: objectID, participant_id: objectID, name, created_at: timestamp,
  state: z.enum(["draft", "ready", "blocked", "not_dispatched", "pending", "unknown", "applied"]),
  reason: text(128), basis: weeklyWalletBasis.optional(), replaces: objectID.optional(),
  application_id: revision.optional(), issuance_id: revision.optional(), usage_pending: z.boolean(),
  lines: z.array(manualLine).max(500), issuance: centIssuance.optional(), expected_balance: groupBalance.optional(),
}).refine(v => v.state !== "ready" || v.basis !== undefined && v.issuance?.balance != null
  && v.expected_balance !== undefined && v.lines.length > 0);
const manualBatch = z.strictObject({ id: z.union([objectID, z.literal("")]), items: z.array(manualItem) })
  .refine(v => v.items.every(row => row.batch_id === v.id) && new Set(v.items.map(row => row.request_id)).size === v.items.length);
export const manualIssuanceConfirmation = z.strictObject({
  request_id: objectID, basis: weeklyWalletBasis, reclaim_limit: manualAmount.optional(),
});
export type ManualIssuanceInput = z.infer<typeof manualIssuanceInput>;
export type ManualIssuanceItem = z.infer<typeof manualItem>;
export type ManualIssuanceBatch = z.infer<typeof manualBatch>;

const poolChange = base.errors({ POOL_CHANGE_BLOCKED: { status: 409, data: authErrorData } });
const poolSave = poolChange.errors({ POOL_MEMBER_LIMIT: { status: 409, data: authErrorData } });
export const poolsContract = {
  manualIssuanceSources: base.route({ method: "POST", path: "/api/v1/pools/manual-issuance/sources" })
    .input(z.strictObject({ pools: manualIssuanceInput.shape.pools, members: z.array(objectID).min(1).max(poolMemberLimit)
      .refine(ids => new Set(ids).size === ids.length) })).output(z.strictObject({ reference: z.boolean(), previous: z.boolean() })),
  planManualIssuance: base.route({ method: "POST", path: "/api/v1/pools/manual-issuance/plan" }).input(manualIssuanceInput).output(manualBatch),
  getManualIssuance: base.route({ method: "POST", path: "/api/v1/pools/manual-issuance/get" }).input(z.strictObject({ id: z.union([objectID, z.literal("")]) })).output(manualBatch),
  previewManualIssuance: base.route({ method: "POST", path: "/api/v1/pools/manual-issuance/preview" })
    .input(z.strictObject({ request_id: objectID, retry: z.boolean() })).output(manualItem),
  applyManualIssuance: base.errors(weeklyWalletApplyErrors).route({ method: "POST", path: "/api/v1/pools/manual-issuance/apply" })
    .input(manualIssuanceConfirmation).output(manualItem),
  create: poolSave.route({ method: "POST", path: "/api/v1/pools/create" }).input(poolCreateInput).output(poolContract),
  update: poolSave.route({ method: "POST", path: "/api/v1/pools/update" }).input(poolUpdateInput).output(poolContract),
  disable: poolChange.route({ method: "POST", path: "/api/v1/pools/disable" }).input(z.strictObject({ id: objectID, revision })).output(poolContract),
  list: base.route({ method: "POST", path: "/api/v1/pools/list" }).input(z.strictObject({ after: z.union([z.literal(""), objectID]), search: text(256), limit: numericPaging.limit })).output(poolsOutputs.list),
  get: base.route({ method: "POST", path: "/api/v1/pools/get" }).input(z.strictObject({ id: objectID })).output(poolContract),
  contract: base.route({ method: "POST", path: "/api/v1/pools/contract" }).input(z.strictObject({ id: revision })).output(poolContract),
  members: base.route({ method: "POST", path: "/api/v1/pools/members" }).input(z.strictObject({ id: revision, after: z.union([z.literal(""), objectID]), limit: numericPaging.limit })).output(poolsOutputs.members),
  history: base.route({ method: "POST", path: "/api/v1/pools/history" }).input(z.strictObject({ id: z.union([z.literal(""), objectID]), ...numericPaging })).output(poolsOutputs.history),
  evidence: base.route({ method: "POST", path: "/api/v1/pools/usage-evidence" }).input(z.strictObject({ capture_id: revision, ...numericPaging })).output(poolsOutputs.evidence),
  weeklyWallet: base.route({ method: "POST", path: "/api/v1/pools/weekly-wallet" }).input(z.strictObject({ id: objectID })).output(weeklyWallet),
  resolveWeeklyWalletCycle: base.route({ method: "POST", path: "/api/v1/pools/weekly-wallet/resolve-cycle" }).input(weeklyWalletCycleInput).output(weeklyWalletCycleInput),
  configureWeeklyWallet: base.route({ method: "POST", path: "/api/v1/pools/weekly-wallet/configure" }).input(weeklyWalletInput).output(weeklyWallet),
  previewWeeklyWalletCalibration: base.route({ method: "POST", path: "/api/v1/pools/weekly-wallet/calibration-preview" })
    .input(z.strictObject({ id: objectID, after: z.union([z.literal(""), objectID]), limit: numericPaging.limit })).output(weeklyWalletCalibrationPreview),
  weeklyWalletRecommendation: base.route({ method: "POST", path: "/api/v1/pools/weekly-wallet/recommendation" }).input(z.strictObject({ id: objectID })).output(weeklyWalletRecommendation),
  recalculateWeeklyWallet: base.errors(weeklyWalletRecalculationErrors)
    .route({ method: "POST", path: "/api/v1/pools/weekly-wallet/recommendation/recalculate" }).input(z.strictObject({ id: objectID })).output(weeklyWalletRecalculation),
  applyWeeklyWallet: base.errors(weeklyWalletApplyErrors).route({ method: "POST", path: "/api/v1/pools/weekly-wallet/apply" })
    .input(z.strictObject({ pool_id: objectID, participant_id: objectID, basis: weeklyWalletBasis, cutoff: timestamp.optional(), reclaim_confirmation: reclaimConfirmation.optional() })).output(weeklyWalletSettlement),
};
export type PoolContract = z.infer<typeof poolContract>;
export type PoolSummary = z.infer<typeof poolSummary>;
export type WeeklyWallet = z.infer<typeof weeklyWallet>;
export type WeeklyWalletRecommendation = z.infer<typeof weeklyWalletRecommendation>;
export type WeeklyWalletCycleConflict = z.infer<typeof weeklyWalletCycleConflict>;
export type WeeklyWalletCalibrationPreview = z.infer<typeof weeklyWalletCalibrationPreview>;
