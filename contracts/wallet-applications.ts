import { oc } from "@orpc/contract";
import { z } from "zod";
import { authErrorData, timestamp } from "./auth";
import { objectID, revision, count } from "./users";
import { participant } from "./participants";
import { walletExpected, walletRead, walletRecommendation } from "./wallets";
import { usageNanos } from "./usage";

export const walletApplicationsVersion = "wallet-applications-v4";
const emptyOrID = z.union([z.literal(""), objectID]);
const emptyOrTime = z.union([z.literal(""), timestamp]);
const hash = z.string().regex(/^[a-f0-9]{64}$/);
export const walletApplicationInput = walletExpected.extend({ request_id: objectID, recommendation_id: count }).strict();
export const nativeWalletDelta = z.string().regex(/^-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,8})?$/)
  .refine(value => Number(value) !== 0);
export const nativeWalletApplicationInput = walletApplicationInput.extend({ native_delta: nativeWalletDelta }).strict();
const requiredReasons = ["WALLET_DEDUCTION_UNVERIFIED", "FULL_USAGE_COVERAGE_UNVERIFIED", "FULL_WALLET_OWNERSHIP_UNVERIFIED", "FREEZE_CONCURRENCY_UNVERIFIED", "NATIVE_PRECISION_UNVERIFIED", "FINANCIAL_APPLICATION_NOT_IMPLEMENTED", "WALLET_WRITE_CAPABILITY_UNVERIFIED", "TARGET_UNAVAILABLE"] as const;
const details = z.strictObject({
  actor_id: objectID, actor_api_key_id: objectID.optional(), input: walletApplicationInput, upstream_user_id: revision,
  evaluated_basis_hash: hash, recommendation_basis_hash: hash.nullable(),
  reasons: z.array(z.enum([...requiredReasons, "RECOMMENDATION_NOT_GENERATED", "RECOMMENDATION_STALE"])).min(8).max(9),
}).refine(value => new Set(value.reasons).size === value.reasons.length && requiredReasons.every(reason => value.reasons.includes(reason)))
  .refine(value => (value.input.recommendation_id === "0") === (value.recommendation_basis_hash === null)
    && (value.input.recommendation_id === "0") === value.reasons.includes("RECOMMENDATION_NOT_GENERATED"));
const nativeApplication = z.strictObject({
  id: revision, participant_id: objectID, participant_name: participant.shape.name, attempted_at: timestamp,
  state: z.literal("rejected"), dispatch_state: z.literal("not_dispatched"), reason: z.literal("FINANCIAL_APPLICATION_UNAVAILABLE"),
  target: z.null(), unit: z.literal("native_wallet"), visibility: z.enum(["administrator", "participant_summary"]), details: details.nullable(),
}).refine(value => value.visibility === "administrator" ? value.details !== null && value.details.input.participant_id === value.participant_id : value.details === null);

const simulation = walletRead.shape.simulation.unwrap();
const scope = walletRead.shape.simulation_scope.unwrap();
const amount = walletRecommendation.shape.target.unwrap();
const money = scope.shape.balance;
const quantum = z.literal("0.00000001");
export const simulatedWalletApplicationInput = walletApplicationInput.extend({ simulation }).strict();
function units(value: string) {
  if (!money.safeParse(value).success) return null;
  const [whole, fraction = ""] = value.split(".");
  return BigInt(whole + fraction.padEnd(8, "0"));
}
function sameAccounts(left: string[], right: string[]) {
  return left.length === right.length && left.every(id => right.includes(id));
}
type Scope = z.infer<typeof scope>;
function closed(value: Scope) {
  return units(value.frozen_balance) === 0n && value.pending_requests === "0" && value.scope_complete
    && value.ledger_closed && value.billing_type === "standard_wallet";
}
const writeRequest = simulation.extend({
  operation_id: hash, user_id: revision, expected_wallet_version: revision, expected_ledger_revision: revision,
  expected_closed_through: timestamp, source_account_ids: scope.shape.source_account_ids,
  target: money.refine(value => /^[0-9]+\.[0-9]{8}$/.test(value)), quantum,
}).strict();
type WriteRequest = z.infer<typeof writeRequest>;
function precondition(before: Scope, request: WriteRequest) {
  return closed(before) && before.epoch === request.epoch && before.user_id === request.user_id
    && before.wallet_version === request.expected_wallet_version && before.ledger_revision === request.expected_ledger_revision
    && before.closed_through === request.expected_closed_through && sameAccounts(before.source_account_ids, request.source_account_ids);
}
const writeIntent = z.strictObject({ request: writeRequest, before: scope, original_target: amount, remainder: amount }).refine(value => {
  if (!amount.safeParse(value.original_target).success || !amount.safeParse(value.remainder).success) return false;
  const target = units(value.request.target), original = value.original_target, remainder = value.remainder;
  return target !== null && precondition(value.before, value.request)
    && target === BigInt(original.numerator) * 100000000n / BigInt(original.denominator)
    && (BigInt(original.numerator) * 100000000n - target * BigInt(original.denominator)) * BigInt(remainder.denominator)
      === BigInt(remainder.numerator) * BigInt(original.denominator) * 100000000n;
});
const writeProof = simulation.extend({
  operation_id: hash, user_id: revision, request_hash: hash, request: writeRequest, state: z.enum(["applied", "rejected"]),
  reason: z.enum(["APPLIED", "PRECONDITION_CHANGED", "WRITE_DENIED"]), before: scope, after: scope, occurred_at: timestamp,
}).strict().refine(value => {
  const before = value.before, after = value.after, at = usageNanos(value.occurred_at);
  if (value.epoch !== value.request.epoch || value.user_id !== value.request.user_id || value.operation_id !== value.request.operation_id
    || [before, after].some(row => row.epoch !== value.epoch || row.user_id !== value.user_id)
    || at === null || (usageNanos(before.closed_through) ?? at + 1n) > at) return false;
  if (value.state === "rejected") return value.reason !== "APPLIED" && JSON.stringify(before) === JSON.stringify(after);
  if (![before.wallet_version, before.ledger_revision, after.wallet_version, after.ledger_revision].every(id => revision.safeParse(id).success)) return false;
  return value.reason === "APPLIED" && precondition(before, value.request) && closed(after)
    && sameAccounts(before.source_account_ids, after.source_account_ids) && after.closed_through === value.occurred_at
    && BigInt(after.wallet_version) === BigInt(before.wallet_version) + 1n && BigInt(after.ledger_revision) === BigInt(before.ledger_revision) + 1n
    && units(after.balance) === units(value.request.target);
});
const simulatedReasons = ["SIMULATION_TARGET_UNAVAILABLE", "SIMULATION_WRITE_UNAVAILABLE", "SIMULATION_UNRESOLVED_APPLICATION", "ZERO_TARGET_PENDING", "RECOMMENDATION_STALE",
  "SIMULATION_PRECONDITION_CHANGED", "SIMULATED_APPLY_PENDING", "SIMULATED_WRITE_RESULT_UNKNOWN", "PROCESS_INTERRUPTED_RESULT_UNKNOWN",
  "SIMULATED_APPLIED", "SIMULATED_PRECONDITION_CHANGED", "SIMULATED_WRITE_DENIED"] as const;
const simulatedDetails = z.strictObject({
  actor_id: objectID, actor_api_key_id: objectID.optional(), input: simulatedWalletApplicationInput, upstream_user_id: revision,
  evaluated_basis_hash: hash, recommendation_basis_hash: hash.nullable(),
  reasons: z.tuple([z.literal("CONDITIONAL_SIMULATION_ONLY"), z.enum(simulatedReasons)]),
  simulation_write: writeIntent.optional(), simulation_proof: writeProof.optional(),
  automation: z.strictObject({ control_revision: revision }).optional(),
});
const simulatedApplication = z.strictObject({
  id: revision, participant_id: objectID, participant_name: participant.shape.name, attempted_at: timestamp, updated_at: timestamp, simulation,
  state: z.enum(["pending", "unknown", "applied", "failed", "rejected"]),
  dispatch_state: z.enum(["pending", "unknown", "confirmed", "confirmed_failed", "not_dispatched"]),
  reason: z.enum([...simulatedReasons, "SIMULATED_APPLICATION_UNAVAILABLE", "SIMULATED_APPLICATION_FAILED"]),
  target: amount.nullable(), unit: z.literal("simulated_wallet_usd"), visibility: z.enum(["administrator", "participant_summary"]), details: simulatedDetails.nullable(),
}).refine(value => {
  const attempted = usageNanos(value.attempted_at), updated = usageNanos(value.updated_at);
  if (attempted === null || updated === null || updated < attempted) return false;
  const expected = { pending: "pending", unknown: "unknown", applied: "confirmed", failed: "confirmed_failed", rejected: "not_dispatched" } as const;
  if (value.dispatch_state !== expected[value.state]) return false;
  if (value.visibility === "participant_summary") {
    return value.details === null && value.target === null && value.reason === ({ pending: "SIMULATED_APPLY_PENDING", unknown: "SIMULATED_WRITE_RESULT_UNKNOWN", applied: "SIMULATED_APPLIED", failed: "SIMULATED_APPLICATION_FAILED", rejected: "SIMULATED_APPLICATION_UNAVAILABLE" } as const)[value.state];
  }
  const detail = value.details;
  if (detail === null || detail.input.participant_id !== value.participant_id || detail.input.simulation.epoch !== value.simulation.epoch || detail.reasons[1] !== value.reason) return false;
  const intent = detail.simulation_write, proof = detail.simulation_proof;
  if (intent && (intent.request.epoch !== value.simulation.epoch || intent.request.user_id !== detail.upstream_user_id)) return false;
  if (proof && (!intent || JSON.stringify(proof.request) !== JSON.stringify(intent.request)
    || proof.state === "applied" && units(proof.before.balance) !== units(intent.before.balance)
    || (usageNanos(proof.occurred_at) ?? updated + 1n) > updated)) return false;
  if (value.state !== "rejected" && (!intent || value.target === null)) return false;
  if (value.target !== null) {
    if (!amount.safeParse(value.target).success || !intent) return false;
    const target = units(intent.request.target);
    if (target === null || target <= 0n || BigInt(value.target.numerator) * 100000000n !== target * BigInt(value.target.denominator)) return false;
  }
  if (value.state === "applied" || value.state === "failed") return proof?.state === (value.state === "applied" ? "applied" : "rejected")
    && value.reason === (value.state === "applied" ? "SIMULATED_APPLIED" : `SIMULATED_${proof.reason}`);
  if (value.state === "pending") return value.reason === "SIMULATED_APPLY_PENDING" && proof === undefined;
  if (value.state === "unknown") return ["SIMULATED_WRITE_RESULT_UNKNOWN", "PROCESS_INTERRUPTED_RESULT_UNKNOWN"].includes(value.reason);
  return ["SIMULATION_TARGET_UNAVAILABLE", "SIMULATION_WRITE_UNAVAILABLE", "SIMULATION_UNRESOLVED_APPLICATION", "ZERO_TARGET_PENDING", "RECOMMENDATION_STALE", "SIMULATION_PRECONDITION_CHANGED"].includes(value.reason) && proof === undefined;
});
const nativeAdjustmentRejections = ["NATIVE_WALLET_PRECONDITION_CHANGED", "NATIVE_WALLET_WRITE_UNAVAILABLE",
  "NATIVE_WALLET_INSUFFICIENT_BALANCE", "SOURCE_WRITE_GRANT_REQUIRED", "UPSTREAM_WRITES_DISABLED", "UPSTREAM_BUSY",
  // Older undispatched requests retained the upstream admission reason.
  "RATE_LIMITED", "UPSTREAM_BUDGET_UNAVAILABLE", "UPSTREAM_BUDGET_CONFIGURATION", "TIMEOUT", "INVALID_RESPONSE"] as const;
const nativeAdjustmentReasons = ["NATIVE_WALLET_ADJUST_PENDING", "NATIVE_WALLET_ADJUSTED", "NATIVE_WALLET_WRITE_UNCONFIRMED",
  ...nativeAdjustmentRejections] as const;
const nativeMoney = walletRead.shape.balance.shape.value.unwrap();
const nativeAdjustmentReceipt = z.strictObject({
  id: revision, participant_id: objectID, participant_name: participant.shape.name, attempted_at: timestamp, updated_at: timestamp,
  state: z.enum(["pending", "unknown", "applied", "rejected"]),
  dispatch_state: z.enum(["pending", "unknown", "confirmed", "not_dispatched"]),
  reason: z.enum(nativeAdjustmentReasons), target: z.null(), unit: z.literal("native_wallet"),
  visibility: z.enum(["administrator", "participant_summary"]),
  details: z.strictObject({
    actor_id: objectID, input: nativeWalletApplicationInput, upstream_user_id: revision,
    evaluated_basis_hash: hash, recommendation_basis_hash: hash.nullable(), reasons: z.array(z.enum(nativeAdjustmentReasons)).length(1),
    native_adjustment: z.strictObject({
      search: z.strictObject({
        pages: z.number().int().nonnegative(), records: z.number().int().nonnegative(), first_id: revision.optional(), last_id: revision.optional(),
        limit: z.enum(["unavailable", "pagination", "invalid", "conflict", "not_found", "balance_unavailable"]).optional(),
      }).optional(),
      balance_before: nativeMoney.nullable(), balance_after: nativeMoney.nullable(), ledger_id: revision.optional(), weekly_issuance: z.literal(true).optional(),
      weekly_target: nativeMoney.optional(), weekly_reclaim: nativeMoney.refine(value => !value.startsWith("-")).optional(),
      weekly_available_after: nativeMoney.optional(),
    }),
  }).nullable(),
}).refine(value => {
  const expected = { pending: "pending", unknown: "unknown", applied: "confirmed", rejected: "not_dispatched" } as const;
  if (value.dispatch_state !== expected[value.state] ||
    value.state === "pending" && value.reason !== "NATIVE_WALLET_ADJUST_PENDING" ||
    value.state === "unknown" && value.reason !== "NATIVE_WALLET_WRITE_UNCONFIRMED" ||
    value.state === "applied" && value.reason !== "NATIVE_WALLET_ADJUSTED" ||
    value.state === "rejected" && !(nativeAdjustmentRejections as readonly string[]).includes(value.reason)) return false;
  const detail = value.details;
  if (value.visibility === "participant_summary") return detail === null;
  if (!detail || detail.input.participant_id !== value.participant_id || detail.reasons[0] !== value.reason) return false;
  const { ledger_id, balance_before, balance_after, weekly_issuance, weekly_target, weekly_reclaim, weekly_available_after } = detail.native_adjustment;
  if ((weekly_target === undefined) !== (weekly_reclaim === undefined)) return false;
  if (weekly_target !== undefined && (!weekly_issuance || balance_before === null)) return false;
  if (weekly_available_after !== undefined && (weekly_target === undefined || value.state !== "applied" || balance_after === null)) return false;
  if (weekly_issuance ? detail.input.native_delta.startsWith("-") && weekly_target === undefined : balance_before === null) return false;
  return value.state === "applied" ? ledger_id !== undefined && (weekly_issuance || balance_after !== null) : ledger_id === undefined && balance_after === null;
});
const reconciledApplication = z.union([simulatedApplication, nativeAdjustmentReceipt]);
export const walletApplication = z.union([nativeApplication, simulatedApplication, nativeAdjustmentReceipt]);
export const walletApplicationQuery = z.strictObject({
  participant_id: emptyOrID, start_at: emptyOrTime, end_at: emptyOrTime, after: count, limit: z.number().int().min(1).max(100),
}).refine(value => {
  if (value.start_at === "" || value.end_at === "") return true;
  const start = usageNanos(value.start_at), end = usageNanos(value.end_at);
  return start !== null && end !== null && end > start;
});
const page = z.strictObject({
  participant_id: emptyOrID, start_at: emptyOrTime, end_at: emptyOrTime,
  requests: z.array(walletApplication).max(100), next_after: revision.nullable(),
}).refine(value => {
  if (!walletApplicationQuery.safeParse({ participant_id: value.participant_id, start_at: value.start_at, end_at: value.end_at, after: "0", limit: 100 }).success) return false;
  const start = value.start_at === "" ? null : usageNanos(value.start_at), end = value.end_at === "" ? null : usageNanos(value.end_at);
  return value.requests.every((row, index) => {
    const previous = value.requests[index - 1], at = usageNanos(row.attempted_at);
    return revision.safeParse(row.id).success && (previous === undefined || revision.safeParse(previous.id).success)
      && (!value.participant_id || row.participant_id === value.participant_id) && (previous === undefined || BigInt(row.id) > BigInt(previous.id) && row.visibility === previous.visibility)
      && at !== null && (start === null || at >= start) && (end === null || at < end);
  }) && (value.next_after === null || value.requests.at(-1)?.id === value.next_after);
});
const recordRef = z.string().min(1).max(160);
const historyMoney = z.string().regex(/^-?\d+(?:\.\d+)?$/);
const correctionKind = z.enum(["credit", "recover", "waive"]);
const correctionInput = z.strictObject({
  record: recordRef, origin: recordRef, amount: nativeWalletDelta.refine(v => !v.startsWith("-") && !/\.\d{3}/.test(v)),
  reason: z.string().trim().min(1).max(512),
});
const correctionReceipt = z.strictObject({
  id: objectID, at: timestamp, actor: objectID, kind: correctionKind, amount: historyMoney, reason: z.string(),
  state: z.enum(["applied", "not_dispatched", "pending", "unknown"]), application_id: revision.optional(), ledger_id: revision.optional(),
}).refine(r => r.kind === "waive" ? r.state === "applied" && !r.application_id && !r.ledger_id
  : !!r.application_id && (r.state === "applied") === !!r.ledger_id);
const historyLine = z.strictObject({
  origin: recordRef, pool_id: emptyOrID, account_id: emptyOrID, period_end: timestamp, phase: z.string(), contract_id: revision.optional(),
  gross: historyMoney.optional(), spent: historyMoney.optional(), advance_spent: historyMoney.optional(), offset: historyMoney.optional(),
  expected: historyMoney.optional(), actual: historyMoney.optional(), recovered: historyMoney.optional(), principal: historyMoney.optional(), paid: historyMoney.optional(),
  difference: historyMoney.optional(), handled: historyMoney, remaining: historyMoney.optional(), action: correctionKind.optional(),
  evidence: z.array(z.string()).optional(), decisions: z.array(correctionReceipt).optional(), findings: z.array(z.string()),
});
const historyEntry = z.strictObject({
  id: recordRef, at: timestamp, participant_id: objectID, name: z.string(), binding: revision, source_id: objectID,
  state: z.enum(["unknown", "not_dispatched", "zero", "confirmed", "local"]), version: z.number().int().nonnegative(),
  application_id: revision.optional(), ledger_id: revision.optional(), net: historyMoney.optional(), corrected_net: historyMoney.optional(), lines: z.array(historyLine),
}).refine(r => (r.state !== "unknown" || !r.net && r.lines.every(l => !l.action)) && (r.state !== "confirmed" || !!r.application_id && !!r.ledger_id && !!r.net));
export const historyQuery = z.strictObject({
  record: recordRef.optional(),
  participant_id: emptyOrID, pool_id: emptyOrID, start_at: emptyOrTime, end_at: emptyOrTime,
  after: z.string().max(160), limit: z.number().int().min(1).max(100),
}).refine(({ pool_id: _, record: _record, ...query }) => walletApplicationQuery.safeParse({ ...query, after: "0" }).success);
const history = z.strictObject({ entries: z.array(historyEntry).max(100), next_after: recordRef.nullable() })
  .refine(p => new Set(p.entries.map(r => r.id)).size === p.entries.length && (!p.next_after || p.next_after === p.entries.at(-1)?.id));
const confirmation = correctionInput.extend({ id: objectID, basis: hash });
const correctionPreview = confirmation.extend({
  kind: correctionKind, limit: historyMoney, original: historyLine, balance: historyMoney.optional(), frozen: historyMoney.optional(),
  protected: historyMoney.optional(), captures: z.array(z.string()).optional(), usage_cutoff: timestamp.optional(),
}).refine(p => p.kind === p.original.action && p.origin === p.original.origin);
export type WalletHistoryEntry = z.infer<typeof historyEntry>;
export type WalletHistoryPage = z.infer<typeof history>;
export type CorrectionPreview = z.infer<typeof correctionPreview>;
const base = oc.errors({
  BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData }, FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData },
  NOT_FOUND: { status: 404, data: authErrorData }, CONFLICT: { status: 409, data: authErrorData }, CONNECTION_NOT_CONFIGURED: { status: 409, data: authErrorData },
  CONNECTION_REVERIFICATION_REQUIRED: { status: 409, data: authErrorData },
  TOO_MANY_REQUESTS: { status: 429, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
});
export const walletApplicationsOutputs = { request: nativeApplication, adjust: nativeAdjustmentReceipt, reconcile: reconciledApplication, get: walletApplication, list: page, history, correctionPreview, correct: correctionReceipt };
export const walletApplicationsContract = {
  request: base.route({ method: "POST", path: "/api/v1/wallet-applications/request" }).input(walletApplicationInput).output(nativeApplication),
  adjust: base.route({ method: "POST", path: "/api/v1/wallet-applications/adjust" }).input(nativeWalletApplicationInput).output(nativeAdjustmentReceipt),
  reconcile: base.route({ method: "POST", path: "/api/v1/wallet-applications/reconcile" }).input(z.strictObject({ id: revision })).output(reconciledApplication),
  get: base.route({ method: "POST", path: "/api/v1/wallet-applications/get" }).input(z.strictObject({ id: revision })).output(walletApplication),
  list: base.route({ method: "POST", path: "/api/v1/wallet-applications/list" }).input(walletApplicationQuery).output(page),
  history: base.route({ method: "POST", path: "/api/v1/wallet-applications/history" }).input(historyQuery).output(history),
  correctionPreview: base.route({ method: "POST", path: "/api/v1/wallet-applications/correction-preview" }).input(correctionInput).output(correctionPreview),
  correct: base.route({ method: "POST", path: "/api/v1/wallet-applications/correct" }).input(confirmation.extend({ debit: z.boolean() })).output(correctionReceipt),
};
export type WalletApplication = z.infer<typeof walletApplication>;
