import assert from "node:assert/strict";
import { test } from "node:test";
import { ORPCError } from "@orpc/client";
import { poolContract, poolCreateInput, poolsOutputs, sharePercent } from "./pools";
import { createPoolsClient } from "./client";

const id = (n: number) => Buffer.alloc(16, n).toString("base64url");
const stamp = "2026-11-01T00:00:00Z";

test("weekly calibration retains distinct signed deltas and positive issuance", () => {
  const issuance = {
    amount: "0", balance: "50", frozen: "20", outstanding_debt: "0", contributions: [],
    target: "5", delta: "-25", reclaim: {
      balance_before: "30", protected: "0", amount: "25", usage_cutoff: stamp, cycles: [], pools: [id(5)],
      confirmed_limit: "25", conservative: false,
    },
  };
  const receipt = {
    id: "1", participant_id: id(3), name: "Member", phase: "reclaim", period_end: stamp, recorded_at: stamp,
    application_id: "1", state: "applied", issuance,
  };
  assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse(receipt).success, true);
  assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({ ...receipt, application_id: null }).success, false);
  assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({ ...receipt, issuance: { ...issuance, delta: "-30" } }).success, false);
});

const input = { source_id: id(1), connection_revision: "1", name: "Local pool", enabled: true,
  accounts: [{ id: id(2), revision: "1" }], participants: [{ id: id(3), revision: "1", share_percent: "99.999999" }, { id: id(4), revision: "1", share_percent: "0.000001" }] };
const contract = { id: "1", pool_id: id(5), revision: "1", name: "Local pool", enabled: true, source_id: id(1), connection_revision: "1",
  effective_at: stamp, ended_at: null, current_revision: "1", is_current: true, source_current: true, visibility: "all_members",
  accounts: [{ id: id(2), revision: "1", name: "Root", source_id: id(1), upstream_id: "9007199254740993", identity_current: true }],
  participants: [{ id: id(3), revision: "1", name: "Member", binding_id: "1", share_percent: "25", enabled: true, binding_current: true }], unallocated_percent: "75" };

test("pool contracts preserve exact percentages, immutable intervals and scoped remainders", () => {
  assert.equal(poolCreateInput.safeParse(input).success, true);
  assert.equal(poolCreateInput.safeParse({ ...input, participants: input.participants.map(p => ({ ...p, share_percent: "50.000001" })) }).success, false);
  for (const value of ["-0", "01", ".5", "1.", "+1", "1e1", "NaN", "100.000001", "0.0000001", "bad"]) assert.equal(sharePercent.safeParse(value).success, false);
  assert.equal(sharePercent.safeParse("100.000000").success, true);
  assert.equal(poolCreateInput.safeParse({ ...input, accounts: [input.accounts[0], input.accounts[0]] }).success, false);
  assert.equal(poolCreateInput.safeParse({ ...input, accounts: [{ ...input.accounts[0], fingerprint: "private" }] }).success, false);
  assert.equal(poolCreateInput.safeParse({ ...input, participants: null }).success, false);
  assert.equal(poolContract.safeParse(contract).success, true);
  assert.equal(poolContract.safeParse({ ...contract, accounts: [{ ...contract.accounts[0], upstream_id: "bad" }] }).success, false);
  assert.equal(poolContract.safeParse({ ...contract, unallocated_percent: "100" }).success, false);
  assert.equal(poolContract.safeParse({ ...contract, ended_at: stamp }).success, false);
  assert.equal(poolContract.safeParse({ ...contract, visibility: "scoped_members", current_revision: null, unallocated_percent: null }).success, true);
  assert.equal(poolContract.safeParse({ ...contract, visibility: "scoped_members" }).success, false);
  assert.equal(poolContract.safeParse({ ...contract, visibility: "scoped_members", current_revision: null, unallocated_percent: null, participants: [] }).success, false);
  assert.equal(poolContract.safeParse({ ...contract, resource_fingerprint: "private" }).success, false);
  const evidence = { upstream_id: "9", participant_id: id(3), contract_id: "1", basis: "recorded_contract" };
  assert.equal(poolsOutputs.evidence.safeParse({ capture_id: "1", records: [evidence, { ...evidence, upstream_id: "10" }], next_after: null }).success, true);
  assert.equal(poolsOutputs.evidence.safeParse({ capture_id: "1", records: [evidence, { ...evidence, upstream_id: "8" }], next_after: null }).success, false);
  assert.equal(poolsOutputs.evidence.safeParse({ capture_id: "1", records: [{ ...evidence, participant_id: null }], next_after: null }).success, false);
});

test("weekly issuance validates positive split, optional balances and first-week capacity", () => {
  const end = "2026-11-08T00:00:00Z";
  const issuance = {
    amount: "80", balance: null, frozen: "10", outstanding_debt: "0",
    contributions: [{
      pool_id: id(5), account_id: id(2), period_start: stamp, period_end: end, name: "Account",
      phase: "settlement", contract_id: "1", estimate_id: "3", share_percent: "40",
      gross: "100", prior_issued: "20", advance_origin: "legacy:single:1", amount: "80", debt: "0", tail: "0", offsets: [],
    }],
  };
  const receipt = {
    id: "1", participant_id: id(3), name: "Member", phase: "settlement", period_end: end, recorded_at: stamp,
    application_id: "1", state: "applied", issuance,
  };
  assert.ok(poolsOutputs.weeklyWalletSettlement.safeParse(receipt).success);
  for (const bad of ["81", "-80", "wrong"]) {
    assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({ ...receipt, issuance: { ...issuance, amount: bad } }).success, false);
  }
  assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({ ...receipt, application_id: null }).success, false);
  const settings = {
    pool_id: id(5), pool_revision: "1", revision: "2", enabled: true, auto_allocate: false, state: "enabled",
    entries: [], issuances: [receipt], first_week_capacity: { [id(2)]: "100" },
  };
  assert.ok(poolsOutputs.weeklyWallet.safeParse(settings).success);
  assert.equal(poolsOutputs.weeklyWallet.safeParse({ ...settings, first_week_capacity: { [id(2)]: "-100" } }).success, false);

  const proposal = { basis: "a".repeat(64), period_end: end, delta: issuance.amount, issuance };
  const recommendation = { participant_id: id(3), pool: { id: id(5), name: "Local pool" }, state: "ready", proposal };
  assert.ok(poolsOutputs.weeklyWalletRecommendation.safeParse(recommendation).success);
  const settlement = { cutoff: "2026-11-04T12:00:00Z", spent: "10", advance_spent: "10", advance_remaining: "10", historical_offset: "0" };
  const split = (terms: typeof settlement) => ({ ...issuance, contributions: [{ ...issuance.contributions[0], settlement: terms }] });
  const parsed = poolsOutputs.weeklyWalletRecommendation.parse({ ...recommendation, proposal: { ...proposal, issuance: split(settlement) } });
  assert.deepEqual(parsed.proposal, { ...proposal, issuance: split(settlement) });
  assert.ok(poolsOutputs.weeklyWalletSettlement.safeParse({ ...receipt, issuance: split(settlement) }).success);
  for (const invalid of [{ spent: "9" }, { advance_remaining: "20" }, { cutoff: end }, { historical_offset: "-1" }]) {
    assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({ ...receipt, issuance: split({ ...settlement, ...invalid }) }).success, false);
  }
  const blocked = { ...proposal, basis: null, blocked_reason: "WRITE_PREFLIGHT_STALE" };
  assert.deepEqual(poolsOutputs.weeklyWalletRecommendation.parse({ ...recommendation, proposal: blocked }).proposal, blocked);
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse({
    ...recommendation, proposal: { ...blocked, basis: proposal.basis },
  }).success, false);
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse({
    ...recommendation, proposal: { ...blocked, blocked_reason: "unrecognized" },
  }).success, false);
  const legacyAmount = "80.00000001";
  const legacyIssuance = { ...issuance, amount: legacyAmount, contributions: [{ ...issuance.contributions[0], amount: legacyAmount }] };
  assert.ok(poolsOutputs.weeklyWallet.safeParse({ ...settings, issuances: [{ ...receipt, issuance: legacyIssuance }] }).success);
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse({
    ...recommendation, proposal: { ...proposal, issuance: legacyIssuance, delta: legacyAmount },
  }).success, false);
});

test("native weekly recommendations and controls preserve exact member settlement evidence", () => {
  const plan = { gross: "30", spent: "35", opening_debt: "0", debt: "5", balance_before: "15", target: "0", contract_id: "2", estimate_id: "9", share_percent: "40" };
  const proposal = { basis: "a".repeat(64), period_end: stamp, plan, delta: "-15" };
  const recommendation = { participant_id: id(3), pool: { id: id(5), name: "Local pool" }, state: "ready", proposal };
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse(recommendation).success, true);
  assert.deepEqual(poolsOutputs.weeklyWalletRecommendation.parse({ ...recommendation, proposal: { ...proposal, basis: null } }).proposal,
    { ...proposal, basis: null });
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse({ ...recommendation, pool: null }).success, false);
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse({ ...recommendation, state: "waiting_actual_cost" }).success, false);
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse({ ...recommendation, proposal: { ...proposal, basis: "unverified" } }).success, false);
  assert.equal(poolsOutputs.weeklyWallet.safeParse({ pool_id: id(5), revision: "2", pool_revision: "3", auto_allocate: true, enabled: false, state: "enabled", entries: [] }).success, true);
});

test("a weekly reference preserves exact amounts and cannot represent a settlement proposal", () => {
  const row = { pool_id: id(5), account_id: id(2), name: "Account", share_percent: "40", amount: "80",
    basis_at: stamp, used_percent: "56", samples: 2, reason: "collecting_samples" };
  const recommendation = { participant_id: id(3), pool: { id: id(5), name: "Local pool" },
    state: "waiting_estimate", proposal: null, reference: { amount: "80", accounts: [row] } };
  const parse = poolsOutputs.weeklyWalletRecommendation.safeParse;
  assert.equal(parse(recommendation).success, true);
  assert.equal(parse({ ...recommendation, reference: { amount: "80", accounts: [{ ...row, basis: "a".repeat(64) }] } }).success, false);
  assert.equal(parse({ ...recommendation, reference: { amount: "80", accounts: [{ ...row, samples: 4 }] } }).success, false);
  const missing = { ...row, account_id: id(6), amount: null, basis_at: null, used_percent: null, samples: 0, reason: "waiting_actual_cost" };
  assert.equal(parse({ ...recommendation, reference: { amount: "80", accounts: [row, missing] } }).success, false);
  assert.equal(parse({ ...recommendation, reference: { amount: null, accounts: [row, missing] } }).success, true);
  assert.equal(parse({ ...recommendation, reference: { amount: "80", accounts: [row], truncated: true } }).success, false);
  assert.equal(parse({ ...recommendation, reference: { amount: null, accounts: [row], truncated: true } }).success, true);
});

test("cycle review preserves the qualified reference without a settlement basis", () => {
  const previous = { pool_id: id(5), account_id: id(2), period_start: stamp, period_end: "2026-11-08T00:00:00Z" };
  const current = { ...previous, period_start: "2026-11-02T00:00:00Z", period_end: "2026-11-09T00:00:00Z" };
  const basis = "b".repeat(64);
  const point = { observation_id: "2", source_at: "2026-11-03T00:00:00Z", used_percent: "28" };
  const conflict = { previous, current, previous_origin: "issuance:13:0", previous_observation: null, current_observation: point, participant_id: id(3), basis };
  assert.ok(poolsOutputs.weeklyWalletCycleConflict.safeParse(conflict).success);
  assert.equal(poolsOutputs.weeklyWalletCycleConflict.safeParse({ ...conflict, current: { ...current, account_id: id(6) } }).success, false);
  const input = { pool_id: id(5), account_id: id(2), participant_id: id(3), basis, decision: "same_cycle" };
  assert.ok(poolsOutputs.weeklyWalletCycleInput.safeParse(input).success);
  assert.equal(poolsOutputs.weeklyWalletCycleInput.safeParse({ ...input, decision: "assume" }).success, false);
  const issue = { pool_id: id(5), account_id: id(2), reason: "cycle_conflict", cycle_conflict: conflict };
  const row = { pool_id: id(5), account_id: id(2), name: "Account", share_percent: "50", amount: "681.37",
    basis_at: point.source_at, used_percent: "28", samples: 3, reason: "ready" };
  const recommendation = { participant_id: id(3), pool: { id: id(5), name: "Local pool" }, state: "cycle_conflict",
    issues: [issue], proposal: null, reference: { amount: "681.37", accounts: [row] } };
  assert.deepEqual(poolsOutputs.weeklyWalletRecommendation.parse(recommendation), recommendation);
  assert.equal(poolsOutputs.weeklyWalletRecommendation.safeParse({ ...recommendation, issues: [{ ...issue, cycle_conflict: undefined }] }).success, false);
});

test("manual and automatic reclaim receipts identify the original credit", () => {
  const cycle = { pool_id: id(5), account_id: id(2), period_start: stamp, period_end: "2026-11-08T00:00:00Z" };
  const end = cycle.period_end;
  const origin = "issuance:13:0";
  for (const [before, prior, amount] of [["435.61", "0", "20"], ["415.61", "20", "15.61"]]) {
    const reclaim = {
      balance_before: before, protected: "0", amount, usage_cutoff: end, cycles: [], pools: [id(5)], expired: [cycle],
      credits: [{ origin, cycle, issued: "50", spent: "14.39", recovered: prior, limit: prior === "0" ? "35.61" : "15.61", captures: ["2026-11-07:capture:9"], complete: true }],
      recoveries: [{ origin, cycle, amount }], conservative: false,
    };
    const receipt = { id: "14", participant_id: id(3), name: "Member", phase: "reclaim", period_end: end, recorded_at: end,
      state: "applied", application_id: "3", issuance: { amount: "0", outstanding_debt: "0", balance: before, frozen: "0",
        delta: "-" + amount, target: prior === "0" ? "415.61" : "400", contributions: [], reclaim } };
    assert.deepEqual(poolsOutputs.weeklyWalletSettlement.parse(receipt), receipt);
    assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({
      ...receipt, issuance: { ...receipt.issuance, reclaim: { ...reclaim, recoveries: [{ origin: "unverified", cycle, amount }] } },
    }).success, false);
  }
});

test("formal surplus, current reclaim and next-cycle offsets preserve their receipt evidence", () => {
  const cycle = { pool_id: id(5), account_id: id(2), period_start: stamp, period_end: "2026-11-08T00:00:00Z" };
  const origin = "issuance:13:0", captures = ["2026-11-02:capture:9"];
  const surplus = {
    ...cycle, name: "Prepaid account", phase: "settlement", contract_id: "2", estimate_id: "7",
    share_percent: "100", gross: "100", prior_issued: "120", amount: "0", debt: "0", tail: "0",
    advance_origin: origin, advance_surplus: "20", offsets: [],
  };
  const topup = {
    ...cycle, account_id: id(8), name: "Another account", phase: "settlement", contract_id: "2", estimate_id: "8",
    share_percent: "100", gross: "45", prior_issued: "0", amount: "30", debt: "0", tail: "0",
    offsets: [{ origin: "issuance:12:0", cycle: { ...cycle, account_id: id(8), period_start: "2026-10-25T00:00:00Z", period_end: stamp }, amount: "15",
      advance_usage: { advance_origin: "issuance:11:0", ledger_id: "4", spent: "115", recovered: "5", captures: ["2026-10-31:capture:8"] } }],
  };
  const reclaim = {
    balance_before: "40", protected: "20", amount: "20", usage_cutoff: "2026-11-03T00:00:00Z", cycles: [], pools: [id(5)],
    credits: [{ origin, cycle, ledger_id: "5", issued: "120", spent: "80", recovered: "0", limit: "20", advance_surplus: "20",
      captures, complete: true }],
    recoveries: [{ origin, cycle, amount: "20" }], conservative: false,
  };
  const issuance = { amount: "30", balance: "40", frozen: "0", outstanding_debt: "0", contributions: [surplus, topup],
    reclaim, target: "50", delta: "10" };
  const receipt = { id: "14", participant_id: id(3), name: "Member", phase: "settlement", period_end: cycle.period_end,
    recorded_at: "2026-11-03T00:00:00Z", state: "applied", application_id: "3", issuance };
  assert.deepEqual(poolsOutputs.weeklyWalletSettlement.parse(receipt), receipt);
  assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({ ...receipt, issuance: { ...issuance, delta: "30", target: "70" } }).success, false);
  assert.equal(poolsOutputs.weeklyWalletSettlement.safeParse({
    ...receipt, issuance: { ...issuance, contributions: [{ ...surplus, advance_surplus: "0" }, topup] },
  }).success, false);
});

test("pool writes validate locally and never replay a lost acknowledgement", async () => {
  let calls = 0;
  const client = createPoolsClient("http://127.0.0.1:3000", (async () => { calls++; throw new TypeError("lost reply"); }) as typeof fetch);
  await assert.rejects(client.create({ ...input, participants: [{ id: id(3), revision: "1", share_percent: "101" }] }));
  assert.equal(calls, 0);
  await assert.rejects(client.create(input));
  assert.equal(calls, 1);
});

test("the weekly application client preserves the declared preflight conflict without replay", async () => {
  const reason = "BASIS_CHANGED";
  let requests = 0;
  const client = createPoolsClient("http://127.0.0.1:3000", (async () => {
    requests++;
    return Response.json({
      defined: true, code: "WEEKLY_ISSUANCE_BLOCKED", status: 409,
      message: "Request could not be completed.", data: { retry_at: null, reason },
    }, { status: 409 });
  }) as typeof fetch);
  await assert.rejects(client.applyWeeklyWallet({ pool_id: id(5), participant_id: id(3), basis: "a".repeat(64) }),
    error => error instanceof ORPCError && error.defined && error.status === 409 && error.code === "WEEKLY_ISSUANCE_BLOCKED" &&
      error.data?.reason === reason);
  assert.equal(requests, 1);
});
