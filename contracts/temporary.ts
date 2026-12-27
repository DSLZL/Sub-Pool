import { oc } from "@orpc/contract";
import { z } from "zod";
import { authErrorData, timestamp } from "./auth";
import { objectID, revision, count } from "./users";
import { usageNanos } from "./usage";
import { walletRecommendation, walletRead } from "./wallets";

export const temporaryVersion = "temporary-v2";
const hash = z.string().regex(/^[a-f0-9]{64}$/), money = z.string().regex(/^(?:0|[1-9]\d{0,15})(?:\.\d{1,8})?$/);
const signed = z.union([money, z.string().regex(/^-(?:0|[1-9]\d{0,15})(?:\.\d{1,8})?$/).refine(value => !/^-0(?:\.0+)?$/.test(value))]);
const units = (value: string) => {
  const negative = value.startsWith("-"), [whole = "0", fraction = ""] = (negative ? value.slice(1) : value).split(".");
  const amount = BigInt(whole) * 100000000n + BigInt(fraction.padEnd(8, "0"));
  return negative ? -amount : amount;
};
const amount = walletRecommendation.shape.target.unwrap();
const simulation = walletRead.shape.simulation.unwrap();
const period = z.strictObject({ kind: z.enum(["short", "seven_day"]), start_at: timestamp, end_at: timestamp,
  duration_seconds: z.string().regex(/^[1-9]\d{0,8}$/), basis: z.literal("native_reset_and_duration") }).refine(value => {
  const start = usageNanos(value.start_at), end = usageNanos(value.end_at);
  return start !== null && end !== null && end > start && end - start === BigInt(value.duration_seconds) * 1000000000n;
});
const member = z.strictObject({ participant_id: objectID, binding_id: revision, user_id: revision, baseline: amount });
const account = z.strictObject({
  account_id: objectID, upstream_id: revision, account_revision: revision, contract_id: revision, contract_head: revision,
  member_head: z.string().max(256000), estimate_revision: revision, management_revision: revision,
  price_version: z.string().min(1).max(128), wallet_multiplier: money, periods: z.array(period).min(1).max(2),
  settlement_period: period, remaining: amount, reserve: amount, members: z.array(member).min(1).max(10_000),
}).refine(value => new Set(value.members.map(row => row.participant_id)).size === value.members.length
  && new Set(value.members.map(row => row.user_id)).size === value.members.length
  && value.periods.some(row => JSON.stringify(row) === JSON.stringify(value.settlement_period)));
const wallet = z.strictObject({ participant_id: objectID, participant_revision: revision, binding_id: revision, connection_revision: revision,
  source_id: objectID, latest_id: revision, user_id: revision, recommendation_id: revision, basis_hash: hash });
const scope = z.strictObject({ simulation, source_id: objectID, connection_revision: revision, policy_revision: revision,
  expires_at: timestamp, latest_deadline: timestamp, accounts: z.array(account).min(1).max(10_000), wallets: z.array(wallet).min(1).max(10_000) }).refine(value => {
  const wallets = new Map(value.wallets.map(row => [row.participant_id, row]));
  return wallets.size === value.wallets.length && new Set(value.accounts.map(row => row.account_id)).size === value.accounts.length
    && value.wallets.every(row => row.source_id === value.source_id && row.connection_revision === value.connection_revision)
    && value.latest_deadline === value.accounts.flatMap(row => row.periods).reduce((earliest, row) => (usageNanos(row.end_at) ?? 0n) < (usageNanos(earliest) ?? 0n) ? row.end_at : earliest, value.latest_deadline)
    && value.wallets.every(wallet => value.accounts.some(account => account.members.some(member => member.participant_id === wallet.participant_id)))
    && value.accounts.every(row => new Set(row.periods.map(period => period.kind)).size === row.periods.length && row.members.every(member => {
      const owner = wallets.get(member.participant_id);
      return owner?.binding_id === member.binding_id && owner.user_id === member.user_id;
    }));
});
const cap = z.strictObject({ account_id: objectID, participant_id: objectID, amount: money });
const exit = z.strictObject({ exited_at: timestamp, reason: z.enum(["deadline", "period_changed", "terminated"]), recorded_at: timestamp, actor_id: objectID.nullable() })
  .refine(value => (usageNanos(value.exited_at) ?? 1n) <= (usageNanos(value.recorded_at) ?? 0n) && (value.reason === "terminated") === (value.actor_id !== null));
export const temporaryRound = z.strictObject({ id: objectID, actor_id: objectID, started_at: timestamp, deadline: timestamp, mode: z.enum(["carry", "no_carry"]),
  scope, caps: z.array(cap).min(1).max(250000), acknowledged_participants: z.array(objectID).min(1).max(10_000), informed: z.boolean(), exit: exit.nullable() }).refine(value => {
  const start = usageNanos(value.started_at), deadline = usageNanos(value.deadline), last = usageNanos(value.scope.latest_deadline);
  const caps = new Map(value.caps.map(row => [row.account_id + ":" + row.participant_id, units(row.amount)]));
  const acknowledged = new Set(value.acknowledged_participants), targets = new Map<string, bigint>();
  if (caps.size !== value.caps.length || acknowledged.size !== value.acknowledged_participants.length || acknowledged.size !== value.scope.wallets.length
    || !value.scope.wallets.every(row => acknowledged.has(row.participant_id))
    || value.caps.length !== value.scope.accounts.reduce((count, row) => count + row.members.length, 0)) return false;
  for (const account of value.scope.accounts) {
    let total = 0n;
    for (const member of account.members) {
      const cap = caps.get(account.account_id + ":" + member.participant_id);
      if (cap === undefined) return false;
      total += cap; targets.set(member.participant_id, (targets.get(member.participant_id) ?? 0n) + cap);
    }
    if (total * BigInt(account.remaining.denominator) > BigInt(account.remaining.numerator) * 100000000n) return false;
  }
  return [...targets.values()].every(value => value > 0n)
    && start !== null && deadline !== null && last !== null && start < deadline && deadline <= last && (value.mode !== "no_carry" || value.informed)
    && (value.exit === null || (usageNanos(value.exit.exited_at) ?? start - 1n) >= start && (usageNanos(value.exit.exited_at) ?? deadline + 1n) <= deadline);
});
const adjustments = z.record(objectID, signed);
export const temporarySettlement = z.strictObject({ round_id: objectID, account_id: objectID,
  state: z.enum(["pending_evidence", "settled", "no_carry", "no_borrowing", "cancelled"]), reason: z.string().min(1).max(128),
  original_period: period, next_period: period.nullable(), ledger_revision: z.union([z.literal(""), revision]), closed_through: timestamp.nullable(),
  round_spent: z.record(objectID, money), period_spent: z.record(objectID, money), adjustments, residuals: z.record(objectID, amount),
}).refine(value => {
  if (value.state === "settled") {
    if (value.next_period === null || value.closed_through === null || value.ledger_revision === ""
      || value.next_period.kind !== value.original_period.kind || value.next_period.start_at !== value.original_period.end_at
      || (usageNanos(value.closed_through) ?? 0n) < (usageNanos(value.original_period.end_at) ?? 1n)
      || Object.keys(value.round_spent).length !== Object.keys(value.period_spent).length
      || !Object.entries(value.round_spent).every(([id, spent]) => value.period_spent[id] !== undefined && units(spent) <= units(value.period_spent[id]))
      || !Object.keys(value.adjustments).every(id => value.round_spent[id] !== undefined)
      || Object.values(value.adjustments).reduce((sum, value) => sum + units(value), 0n) !== 0n) return false;
    return true;
  }
  return Object.keys(value.adjustments).length === 0;
});
const temporaryReminders = z.strictObject({ revision: count, enabled: z.boolean(), threshold: money.nullable() }).refine(value =>
  value.enabled ? value.revision !== "0" && value.threshold !== null && Number(value.threshold) > 0 && Number(value.threshold) < 100 : value.threshold === null);
const temporaryRights = z.strictObject({ round_id: objectID, account_id: objectID, revision: count, period: period.nullable(), adjustments });
export const temporaryRoundDetails = z.strictObject({ round: temporaryRound, settlements: z.array(temporarySettlement).max(10_000), reminders: temporaryReminders })
  .refine(value => new Set(value.settlements.map(row => row.account_id)).size === value.settlements.length
    && value.settlements.every(row => row.round_id === value.round.id && value.round.scope.accounts.some(account => account.account_id === row.account_id)));
const summary = z.strictObject({id: objectID, source_id: objectID, simulation, started_at: timestamp, deadline: timestamp, mode: z.enum(["carry", "no_carry"]),
  exit: exit.nullable(), accounts: z.number().int().min(1).max(10_000), rights_state: z.enum(["none", "pending_evidence", "processed"])})
  .refine(value => (usageNanos(value.started_at) ?? 1n) < (usageNanos(value.deadline) ?? 0n)
    && (value.exit === null ? value.rights_state === "none" : (usageNanos(value.exit.exited_at) ?? 0n) >= (usageNanos(value.started_at) ?? 1n)
      && (usageNanos(value.exit.exited_at) ?? 1n) <= (usageNanos(value.deadline) ?? 0n)));
export const temporaryHistory = z.strictObject({rounds: z.array(summary).max(100), next_after: objectID.nullable()})
  .refine(value => value.rounds.every((row, index) => { const before = value.rounds[index-1]; if (!before) return true;
    const a = usageNanos(before.started_at), b = usageNanos(row.started_at);
    return a !== null && b !== null && (a > b || a === b && before.id > row.id);
  }) && (value.next_after === null || value.rounds.at(-1)?.id === value.next_after));
const base = oc.errors({
  BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData },
  FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData },
  NOT_FOUND: { status: 404, data: authErrorData }, CONFLICT: { status: 409, data: authErrorData }, TOO_MANY_REQUESTS: { status: 429, data: authErrorData },
  SECRET_STORAGE_UNAVAILABLE: { status: 503, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
});
export const temporaryOutputs = { round: temporaryRoundDetails, history: temporaryHistory, rights: temporaryRights };
const allowanceAmount = z.string().regex(/^(?:0|[1-9]\d{0,11})(?:\.\d{1,2})?$/);
const walletValue = z.string().regex(/^(?:0|[1-9]\d{0,18})(?:\.\d{1,36})?$/);
const allowanceKey = z.strictObject({ id: objectID, revision });
const allowanceReserve = allowanceKey.extend({ percent: z.number().int().min(0).max(100) });
const allowanceState = z.enum(["pending", "active", "review", "settling", "settled"]);
const allowanceFields = z.strictObject({
  pool: allowanceKey, mode: z.enum(["timed", "amount", "both"]), strategy: z.enum(["share", "arrival", "demand", "manual"]),
  source: z.enum(["shared", "unassigned", "transfer", "overdraft"]), donor: z.union([z.literal(""), objectID]),
  cross_period: z.boolean(), until: timestamp.nullable(),
  members: z.array(z.strictObject({ id: objectID, amount: allowanceAmount.refine(v => Number(v) > 0), assigned: allowanceAmount.optional() })).min(1).max(10000),
}).refine(v => (v.mode === "amount") === (v.until === null) && (v.source === "transfer") === !!v.donor
  && v.members.every(m => m.id !== v.donor && (v.strategy === "manual") === (m.assigned !== undefined) && Number(m.assigned ?? 0) <= Number(m.amount))
  && new Set(v.members.map(m => m.id)).size === v.members.length);
export const allowanceInput = allowanceFields;
const allowanceOperation = z.strictObject({
  id: objectID, kind: z.enum(["issue", "transfer", "recover", "return"]), amount: walletValue, frozen: walletValue, at: timestamp,
  application: revision, period_end: timestamp, ledger: revision.optional(), confirmed: timestamp.optional(),
  state: z.enum(["pending", "unknown", "applied", "not_dispatched"]),
}).refine(v => (v.state === "applied") === !!v.ledger && !!v.ledger === !!v.confirmed);
const allowanceLine = z.strictObject({
  participant_id: objectID, binding: revision, name: z.string(), account_id: objectID, pool_id: objectID,
  period_start: timestamp, period_end: timestamp, anchor_end: timestamp.optional(), cycle_resolution: z.string().optional(),
  limit: walletValue, committed: walletValue, issued: walletValue, used: walletValue, recovered: walletValue, transferred: walletValue, returned: walletValue,
  unused: walletValue, to_return: walletValue,
  debt: walletValue, state: allowanceState, reason: z.string().optional(), closing: z.boolean(), check_after: timestamp.optional(),
  cutoff: timestamp.optional(), captures: z.array(z.string()).optional(), operations: z.array(allowanceOperation).optional(),
  debits: z.array(z.strictObject({ id: revision, at: timestamp, amount: walletValue, operation: objectID })).optional(),
});
export const allowanceRound = z.strictObject({
  id: objectID, revision, input: allowanceFields, basis: hash, actor: objectID, actor_revision: revision, source_id: objectID, grant: revision,
  connection_revision: revision, contract: revision, donor_binding: revision.optional(), donor_name: z.string().optional(), reserve: allowanceReserve,
  capacity: z.array(z.strictObject({ account_id: objectID, name: z.string(), period_start: timestamp, period_end: timestamp, at: timestamp,
    total: walletValue, remaining: z.string().regex(/^-?\d+(?:\.\d+)?$/), held: walletValue, available: walletValue, risk: z.literal("STALE_ESTIMATE").optional() })),
  lines: z.array(allowanceLine), state: allowanceState, created_at: timestamp, stopped: z.boolean(), cursor: z.number().int().nonnegative(), risk_accepted: z.boolean(),
}).refine(r => {
  const members = new Set(r.input.members.map(m => m.id)), accounts = new Set(r.capacity.map(c => c.account_id));
  return r.reserve.id === r.input.pool.id && r.lines.every(l => l.pool_id === r.input.pool.id && members.has(l.participant_id) && accounts.has(l.account_id));
});
const allowanceHistory = z.strictObject({
  rounds: z.array(z.strictObject({ id: objectID, name: z.string(), count: z.number().int().positive(), state: allowanceState, created_at: timestamp })).max(100),
  next_after: objectID.nullable(),
});
export type AllowanceInput = z.infer<typeof allowanceInput>;
export type AllowanceRound = z.infer<typeof allowanceRound>;
export type AllowanceHistory = z.infer<typeof allowanceHistory>;
const allowanceBase = base.errors({
  WEEKLY_ISSUANCE_BLOCKED: { status: 409, data: authErrorData.extend({ reason: z.string().min(1) }) },
  WEEKLY_ISSUANCE_UNAVAILABLE: { status: 503, data: authErrorData.extend({ reason: z.literal("UPSTREAM_BUSY") }) },
});
export const temporaryContract = {
  allowanceReserve: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/reserve" }).input(z.strictObject({ id: objectID })).output(allowanceReserve),
  configureAllowance: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/configure" }).input(allowanceReserve).output(allowanceReserve),
  previewAllowance: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/preview" }).input(z.strictObject({ input: allowanceInput })).output(allowanceRound),
  createAllowance: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/create" }).input(z.strictObject({
    id: objectID, input: allowanceInput, basis: hash, accept: z.literal(true), risk: z.boolean(), transfer: z.boolean(),
  }).refine(v => v.input.source !== "transfer" || v.transfer)).output(allowanceRound),
  renewAllowance: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/renew" }).input(allowanceKey.extend({ until: timestamp })).output(allowanceRound),
  endAllowance: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/end" }).input(allowanceKey).output(allowanceRound),
  getAllowance: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/get" }).input(z.strictObject({ id: objectID })).output(allowanceRound),
  listAllowances: allowanceBase.route({ method: "POST", path: "/api/v1/temporary/allowances/history" }).input(z.strictObject({ after: z.union([z.literal(""), objectID]), limit: z.number().int().min(1).max(100) })).output(allowanceHistory),
  round: base.route({ method: "POST", path: "/api/v1/temporary/round" }).input(z.strictObject({ round_id: objectID })).output(temporaryRoundDetails),
  history: base.route({ method: "POST", path: "/api/v1/temporary/history" }).input(z.strictObject({after: z.union([z.literal(""), objectID]), limit: z.number().int().min(1).max(100)})).output(temporaryHistory),
  rights: base.route({ method: "POST", path: "/api/v1/temporary/rights" }).input(z.strictObject({ round_id: objectID, account_id: objectID })).output(temporaryRights),
};
