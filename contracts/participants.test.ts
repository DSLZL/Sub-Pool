import { test } from "node:test";
import assert from "node:assert/strict";
import { ORPCError } from "@orpc/client";
import { attributedUsage, participant, participantDeleteResultInput, participantDeletion, participantExit, participantExitInput, participantExitResultInput,
  participantsOutputs, usageAttribution, usageHistoryRange } from "./participants";
import { revision } from "./users";
import { createParticipantsClient } from "./client";

const id = "a".repeat(21) + "A";
const timestamp = "2026-11-01T00:00:00Z";
const metrics = { input_tokens: "9007199254740993", output_tokens: "0", cache_creation_tokens: null, cache_read_tokens: null,
  cache_creation_5m_tokens: null, cache_creation_1h_tokens: null, image_input_tokens: null, image_output_tokens: null,
  total_cost: "0.1", actual_cost: "0.2", account_stats_cost: null };
const attribution = { participant_id: id, binding_id: "1", participant_name: "Member", basis: "local_binding_at_log_time" };
const fact = { id: "9007199254740993", user_id: "21", api_key_id: "31", group_id: null, subscription_id: null, request_id: null,
  model: "requested", upstream_model: "forwarded", upstream_response_model: null, billing_mode: null, billing_type: 0, billing_candidate: "wallet",
  deduction_state: "unknown", rate_multiplier: null, account_rate_multiplier: null, created_at: timestamp, metrics };
const summary = { request_count: "1", metrics };

test("participant contracts preserve recorded attribution, redact private identity and safely reject invalid native IDs", () => {
  const p = { id, revision: "1", name: "Member", contact: null, notes: null, enabled: true, created_at: timestamp, saved_at: timestamp, source_current: true,
    binding: { id: "1", participant_id: id, source_id: id, upstream_user_id: "21", started_at: timestamp, ended_at: null, identity: null } };
  assert.ok(participant.safeParse(p).success);
  assert.equal(participant.safeParse({ ...p, notes: "private note" }).success, false);
  assert.equal(usageAttribution.safeParse({ ...attribution, basis: "mapping_not_recorded" }).success, false);
  const view = { start_at: timestamp, end_at: "2026-11-01T01:00:00Z", oldest_capture_at: timestamp, newest_capture_at: timestamp, summary, assigned: summary, unassigned: null, unassigned_visible: false,
    groups: [{ account_id: id, participant_id: id, basis: "local_binding_at_log_time", ...summary }], grain: "hour",
    buckets: [{ start_at: timestamp, end_at: "2026-11-01T01:00:00Z", ...summary }], records: [{ capture_id: "1", account_id: id, attribution, fact }], next_after: null,
    complete: false, settlement_eligible: false, currency: "USD", timestamp_basis: "native_created_at",
    limitations: ["RETENTION_UNVERIFIED", "OFFSET_SNAPSHOT_UNVERIFIED", "HISTORICAL_BILLING_PATH_UNKNOWN", "REQUEST_START_TIME_UNAVAILABLE", "ONLY_RECORDED_BINDING_INTERVALS", "ONLY_SELECTED_CAPTURES"] };
  assert.ok(attributedUsage.safeParse(view).success);
  const window = { ...view, query_start_at: timestamp, query_end_at: view.end_at };
  assert.ok(participantsOutputs.window.safeParse(window).success);
  assert.equal(participantsOutputs.window.safeParse(view).success, false);
  assert.equal(attributedUsage.safeParse({ ...view, query_start_at: timestamp }).success, false);
  assert.equal(attributedUsage.safeParse({ ...window, query_start_at: null }).success, false);
  assert.equal(attributedUsage.safeParse({ ...window, query_start_at: "2026-11-01T00:00:00.000000001Z" }).success, false);
  assert.equal(attributedUsage.safeParse({ ...window, query_end_at: "2026-11-01T00:00:00.000000001Z" }).success, false);
  assert.equal(attributedUsage.safeParse({ ...view, complete: true }).success, false);
  assert.equal(attributedUsage.safeParse({ ...view, unassigned_visible: true }).success, false);
  assert.equal(attributedUsage.safeParse({ ...view, assigned: { ...summary, request_count: "0" } }).success, false);
  assert.equal(attributedUsage.safeParse({ ...view, records: [{ capture_id: "1", account_id: id, fact,
    attribution: { participant_id: null, binding_id: null, participant_name: null, basis: "outside_recorded_binding" } }] }).success, false);
  assert.equal(attributedUsage.safeParse({ ...view, summary: { ...summary, request_count: "bad" } }).success, false);
  for (const invalid of ["bad", "1.bad", "NaN", "01", "9223372036854775808", "1".repeat(64)]) {
    assert.doesNotThrow(() => revision.safeParse(invalid));
    assert.equal(revision.safeParse(invalid).success, false);
  }
});

test("windowed usage validates exact UTC ranges before dispatch and keeps its fixed read route", async () => {
  let calls = 0;
  const input = { capture_ids: ["1"], participant_id: "", model: "", api_key_id: "", grain: "day" as const, after: "0", limit: 100,
    start_at: timestamp, end_at: "2026-11-01T00:00:00.000000001Z" };
  const client = createParticipantsClient("http://127.0.0.1:3000", async (url, init) => {
    calls++;
    const request = new Request(url, init);
    assert.equal(request.url, "http://127.0.0.1:3000/api/v1/participants/usage/window");
    assert.deepEqual(await request.json(), input);
    return Response.json({ defined: true, code: "NOT_FOUND", status: 404, message: "unavailable", data: { retry_at: null } }, { status: 404 });
  });
  for (const bad of [{ start_at: "" }, { start_at: null }, { end_at: timestamp }, { end_at: "2026-12-03T00:00:00Z" }, { start_at: "1969-12-31T23:59:59Z" }, { start_at: "2026-11-01T00:00:00+00:00" }]) {
    await assert.rejects(client.window({ ...input, ...bad } as never));
  }
  assert.equal(calls, 0);
  await assert.rejects(client.window(input), error => error instanceof ORPCError && error.defined && error.status === 404);
  assert.equal(calls, 1);
});

test("participant mutations validate locally and never retry a lost reply", async () => {
  let calls = 0;
  const client = createParticipantsClient("http://127.0.0.1:3000", async () => { calls++; throw new TypeError("lost reply"); });
  const input = { source_id: id, connection_revision: "1", upstream_id: "21", name: "Member", contact: "", notes: "", enabled: true };
  await assert.rejects(client.create({ ...input, role: "admin" } as never));
  await assert.rejects(client.usage({ capture_ids: ["1"], participant_id: "", model: "", api_key_id: "", grain: "day", after: "1.bad", limit: 100 }));
  assert.equal(calls, 0);
  await assert.rejects(client.create(input));
  assert.equal(calls, 1);
});

test("deletion and exit receipts keep exact committed revisions and cannot invent settlement or change a binding", () => {
  const deletion = { participant_id: id, previous_revision: "9007199254740993", revision: "9007199254740994", binding_id: "3", name: "Member", effective_at: "2026-11-15T01:02:03.000001Z" };
  const exit = { ...deletion, pool_contract_ids: ["9", "10"] };
  assert.deepEqual(participantDeletion.parse(deletion), deletion);
  assert.deepEqual(participantExit.parse(exit), exit);
  assert.ok(participantExit.safeParse({ ...exit, pool_contract_ids: [] }).success);
  for (const change of [{ revision: deletion.previous_revision }, { revision: "9007199254740995" }, { binding_id: "0" }, { settlement_complete: true }, { effective_at: "invalid" }]) {
    assert.equal(participantDeletion.safeParse({ ...deletion, ...change }).success, false);
    assert.equal(participantExit.safeParse({ ...exit, ...change }).success, false);
  }
  assert.equal(participantExit.safeParse({ ...exit, pool_contract_ids: ["9", "9"] }).success, false);
  assert.ok(participantDeleteResultInput.safeParse({ id, revision: "1" }).success);
  assert.equal(participantDeleteResultInput.safeParse({ id, revision: "1", confirmation: "Member" }).success, false);
  assert.ok(participantExitInput.safeParse({ id, revision: "1", confirmation: "Member" }).success);
  assert.equal(participantExitInput.safeParse({ id, revision: "1", confirmation: "Member", confirmed: true }).success, false);
  assert.equal(participantExitResultInput.safeParse({ id, revision: "1", confirmation: "Member" }).success, false);
});

test("explicit history ranges keep native nanosecond UTC and bounded half-open intervals", () => {
  assert.ok(usageHistoryRange.safeParse({ start_at: "2026-11-01T00:00:00.000000001Z", end_at: "2026-11-01T00:00:00.000000002Z" }).success);
  for (const value of [
    { start_at: "2026-11-02T00:00:00Z", end_at: "2026-11-01T00:00:00Z" },
    { start_at: "2025-01-01T00:00:00Z", end_at: "2026-11-01T00:00:00Z" },
    { start_at: "2026-11-01T00:00:00+08:00", end_at: "2026-11-02T00:00:00Z" },
  ]) assert.equal(usageHistoryRange.safeParse(value).success, false);
});
