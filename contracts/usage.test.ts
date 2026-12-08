import assert from "node:assert/strict";
import { test } from "node:test";
import { usageCapture, usageFact, usageOutputs } from "./usage";
import { createUsageClient } from "./client";

const id = "a".repeat(21) + "A";
const timestamp = "2026-11-01T00:00:00Z";
const metrics = { input_tokens: "9007199254740993", output_tokens: "0", cache_creation_tokens: null, cache_read_tokens: null,
  cache_creation_5m_tokens: null, cache_creation_1h_tokens: null, image_input_tokens: null, image_output_tokens: null,
  total_cost: "0.000000000000000001", actual_cost: "0.2", account_stats_cost: null };
const fact = { id: "9007199254740993", user_id: "1", api_key_id: "2", group_id: null, subscription_id: null,
  request_id: null, model: "requested", upstream_model: "forwarded", upstream_response_model: null, billing_mode: "token",
  billing_type: 0, billing_candidate: "wallet", deduction_state: "unknown", rate_multiplier: null, account_rate_multiplier: null, created_at: timestamp, metrics };
const capture = { id: "1", account_id: id, source_id: id, connection_revision: "1", account_revision: "1", upstream_account_id: "1",
  start_at: timestamp, end_at: "2026-11-02T00:00:00Z", started_at: timestamp, captured_at: timestamp, source_current: true, connection_current: true,
  state: "exhausted", read: { id: "usage.read", state: "available", reason: "VERIFIED_READ", http_status: 200, latency_ms: 1 }, pages_read: 1,
  upstream_day_total: "1", scanned_count: "1", observed_count: "1", timestamp_basis: "native_created_at", currency: "USD", complete: false, settlement_eligible: false,
  limitations: ["RETENTION_UNVERIFIED", "OFFSET_SNAPSHOT_UNVERIFIED", "HISTORICAL_BILLING_PATH_UNKNOWN", "PARTICIPANT_MAPPING_UNAVAILABLE", "REQUEST_START_TIME_UNAVAILABLE"] };

test("usage facts keep exact independent costs and fail closed on completeness and deduction claims", () => {
  assert.ok(usageFact.safeParse(fact).success);
  assert.ok(usageCapture.safeParse(capture).success);
  for (const forged of [{ ...fact, metrics: { ...metrics, input_tokens: 9007199254740992 } }, { ...fact, deduction_state: "confirmed" },
    { ...fact, api_key: "secret" }, { ...fact, billing_candidate: "subscription" }]) {
    assert.equal(usageFact.safeParse(forged).success, false);
  }
  for (const forged of [{ ...capture, complete: true }, { ...capture, settlement_eligible: true }, { ...capture, limitations: [] },
    { ...capture, observed_count: "2" }, { ...capture, observed_count: "invalid" }, { ...capture, source_current: false }]) {
    assert.equal(usageCapture.safeParse(forged).success, false);
  }
  assert.equal(usageOutputs.captures.safeParse({ captures: [{ ...capture, id: "10" }, { ...capture, id: "9" }], next_after: null }).success, false);
});

test("usage client validates nanosecond windows and never retries an interrupted queue request", async () => {
  let calls = 0;
  const client = createUsageClient("https://example.test", async () => { calls++; throw new TypeError("response lost"); });
  const input = { id, revision: "1", source_id: id, connection_revision: "1", start_at: "2026-11-01T00:00:00.000000001Z", end_at: "2026-11-01T00:00:00.000000002Z" };
  await assert.rejects(client.queueDays(input));
  assert.equal(calls, 1);
  await assert.rejects(client.queueDays({ ...input, end_at: input.start_at }));
  await assert.rejects(client.queueDays({ ...input, end_at: "2026-11-01T00:00:00.000000000Z" }));
  assert.equal(calls, 1);
  const forged = createUsageClient("https://example.test", async () => Response.json({ ...capture, complete: true }));
  await assert.rejects(forged.queueDays({ ...input, start_at: timestamp, end_at: "2026-11-02T00:00:00Z" }));
});

test("published usage days allow large and zero verified scans with separate financial gates", () => {
  const large = { ...capture, collection_day: "2026-11-01", pages_read: 500,
    scanned_count: "50000", observed_count: "50000", upstream_day_total: "50000" };
  assert.ok(usageCapture.safeParse(large).success);
  assert.ok(usageCapture.safeParse({ ...large, pages_read: 1, scanned_count: "0", observed_count: "0", upstream_day_total: "0" }).success);
  for (const invalid of [{ ...large, collection_day: undefined }, { ...large, complete: true },
    { ...large, state: "partial" }, { ...large, collection_day: "2026-11-02" }]) {
    assert.equal(usageCapture.safeParse(invalid).success, false);
  }
  const day = { day: "2026-11-01", state: "complete", records: "0", total: "0",
    reason: "VERIFIED_READ", completed_at: timestamp, next_attempt_at: null };
  assert.ok(usageOutputs.days.safeParse({ days: [day] }).success);
  assert.equal(usageOutputs.days.safeParse({ days: [{ ...day, total: null }] }).success, false);
});
