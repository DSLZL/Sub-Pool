import { test } from "node:test";
import assert from "node:assert/strict";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { participantsOutputs, type AttributedUsage } from "@sub-pool/contracts/participants";
import { LineChart } from "@/components/charts";
import { Val } from "@/components/ui";
import { millionTokens, usageDayCost, usageTrend, usageWindow } from "./usage-data";
import { proxyAPI } from "./api-proxy";
import { readRecordedUsagePage } from "./recorded-usage-page";

const id = (n: number) => { const bytes = Buffer.alloc(16); bytes.writeUInt32BE(n, 12); return bytes.toString("base64url"); };
const window = { start_at: "2026-11-01T00:00:00Z", end_at: "2026-11-03T00:00:00Z" };
const settings = { timezone: "UTC", revision: "3" };
const metrics = { input_tokens: "9007199254740993", output_tokens: "0", cache_creation_tokens: null, cache_read_tokens: null,
  cache_creation_5m_tokens: null, cache_creation_1h_tokens: null, image_input_tokens: null, image_output_tokens: null,
  total_cost: "9007199254740993.000000000000000001", actual_cost: "0", account_stats_cost: null };
const summary = { request_count: "3", metrics };
const records = ["9.9", "9.10", "10.9007199254740993"].map((cursor, index) => {
  const [capture_id, factID] = cursor.split(".");
  return { capture_id, account_id: id(index === 2 ? 2 : 1), attribution: { participant_id: id(3), binding_id: "1", participant_name: "Recorded member", basis: "local_binding_at_log_time" },
    fact: { id: factID, user_id: "21", api_key_id: "9007199254740993", group_id: null, subscription_id: null, request_id: null,
      model: "requested", upstream_model: "forwarded", upstream_response_model: null, billing_mode: null, billing_type: 0, billing_candidate: "wallet", deduction_state: "unknown",
      rate_multiplier: null, account_rate_multiplier: null, created_at: "2026-11-01T12:00:00.000000001Z", metrics } };
});
const view = (page: number, all = false): AttributedUsage => participantsOutputs.window.parse({
  start_at: window.start_at, end_at: "2026-11-04T00:00:00Z", query_start_at: window.start_at, query_end_at: window.end_at,
  oldest_capture_at: window.end_at, newest_capture_at: window.end_at, summary, assigned: summary, unassigned: null, unassigned_visible: false,
  groups: [1, 2].map((account, index) => ({ account_id: id(account), participant_id: id(3), basis: "local_binding_at_log_time", ...summary, request_count: index ? "1" : "2" })),
  grain: "day", buckets: [{ ...window, end_at: "2026-11-02T00:00:00Z", ...summary }], records: all ? records : [records[page]], next_after: all || page === 2 ? null : `${records[page].capture_id}.${records[page].fact.id}`,
  complete: false, settlement_eligible: false, currency: "USD", timestamp_basis: "native_created_at",
  limitations: ["RETENTION_UNVERIFIED", "OFFSET_SNAPSHOT_UNVERIFIED", "HISTORICAL_BILLING_PATH_UNKNOWN", "REQUEST_START_TIME_UNAVAILABLE", "ONLY_RECORDED_BINDING_INTERVALS", "ONLY_SELECTED_CAPTURES"],
});
const accounts = [1, 2].map(n => ({ id: id(n) }));
const historyView = (page: number, all = false) => participantsOutputs.history.parse({ ...view(page, all), history: {
  basis: "selected_captures", timezone: "UTC", settings_revision: settings.revision, authority_revision: "7", selections: accounts.map(account => ({
    id: account.id === id(1) ? "9" : "10", account_id: account.id, start_at: window.start_at, end_at: "2026-11-04T00:00:00Z", captured_at: window.end_at,
  })),
} });

test("usage windows use actual UTC calendar bounds and exact million-token text", () => {
  assert.deepEqual(usageWindow(7, new Date("2026-11-07T23:00:00-08:00")), { start_at: "2026-11-02T00:00:00.000Z", end_at: "2026-11-08T07:00:00.000Z" });
  assert.equal(usageWindow(14, new Date("2026-11-08T07:00:00Z")).start_at, "2026-10-26T00:00:00.000Z");
  assert.equal(millionTokens("9007199254740993"), "9007199254.740993");
  assert.equal(millionTokens("1"), "0.000001");
  assert.equal(millionTokens("0"), "0");
  assert.equal(millionTokens(null), null);
  assert.throws(() => millionTokens("1.5"));
});

test("usage trend stays empty without any reported participant costs", () => {
  const unknown = view(0).buckets.map(bucket => ({ ...bucket, metrics: { ...bucket.metrics, actual_cost: null } }));
  assert.equal(usageTrend(window, []), null);
  assert.equal(usageTrend(window, [[], unknown]), null);
});

test("recorded usage returns detail and participant trend in one read and rejects a changed page basis", async () => {
  const requested: number[] = [];
  const original = historyView(0);
  const basis = "a".repeat(64);
  let basisChanged = false;
  const read: Parameters<typeof readRecordedUsagePage>[0] = async input => {
    requested.push(input.limit);
    assert.equal(input.participant_breakdown, "day");
    return { view: original, basis: basisChanged ? "b".repeat(64) : basis, missing_accounts: [],
      participant_breakdown: [{ participant_id: id(3), summary: original.summary, buckets: original.buckets }] };
  };
  const signal = new AbortController().signal;
  const readPage = (cursor: { after: string; basis: string } | null = null) => readRecordedUsagePage(read,
    accounts, window, { ...settings, authority: "7" }, "", cursor, signal, { breakdown: "day" });
  const page = await readPage();
  assert.equal(page.records.length, 1);
  assert.equal(page.view?.summary.metrics.total_cost, metrics.total_cost);
  assert.deepEqual(page.byParticipant[id(3)].buckets, original.buckets);
  assert.deepEqual(requested, [100]);
  basisChanged = true;
  await assert.rejects(readPage({ after: "1.2", basis }), /pagination basis changed/);
});

test("saved-zone windows and trends follow civil days across DST and missing midnights", () => {
  assert.equal(usageWindow(7, new Date("2026-03-10T12:00:00Z"), "America/Los_Angeles").start_at, "2026-03-04T08:00:00.000Z");
  assert.equal(usageWindow(7, new Date("2026-09-12T12:00:00Z"), "America/Santiago").start_at, "2026-09-06T04:00:00.000Z");
  assert.equal(usageWindow(7, new Date("2026-11-08T12:00:00Z"), "Asia/Kathmandu").start_at, "2026-11-01T18:15:00.000Z");
  const range = usageWindow(7, new Date("2026-11-03T12:00:00Z"), "America/Los_Angeles");
  const trend = usageTrend(range, [[{ ...summary, start_at: "2026-11-01T07:00:00Z", end_at: "2026-11-02T08:00:00Z" }]], "America/Los_Angeles");
  assert.deepEqual(trend, {
    labels: ["2026-10-28", "2026-10-29", "2026-10-30", "2026-10-31", "2026-11-01", "2026-11-02", "2026-11-03"],
    values: [[null, null, null, null, "0.00", null, null]],
  });
  const skippedRange = { start_at: "2011-12-29T10:00:00Z", end_at: "2011-12-31T10:00:00Z" };
  const skipped = usageTrend(skippedRange, [[{ ...summary, ...skippedRange }]], "Pacific/Apia");
  assert.deepEqual(skipped?.labels, ["2011-12-29", "2011-12-31"]);
});

test("repeated calendar dates add disjoint costs exactly and preserve unknown segments", () => {
  const timezone = "America/Goose_Bay", range = { start_at: "1988-10-30T02:00:00Z", end_at: "1988-10-31T04:00:00Z" };
  const buckets: AttributedUsage["buckets"] = [
    { ...summary, start_at: "1988-10-30T02:00:00Z", end_at: "1988-10-30T02:01:00Z", metrics: { ...metrics, actual_cost: "9007199254740993.004", total_cost: "0" } },
    { ...summary, start_at: "1988-10-30T02:01:00Z", end_at: "1988-10-30T04:00:00Z", metrics: { ...metrics, actual_cost: "2", total_cost: "3" } },
    { ...summary, start_at: "1988-10-30T04:00:00Z", end_at: range.end_at, metrics: { ...metrics, actual_cost: "0.004", total_cost: "0" } },
  ];
  assert.deepEqual(usageTrend(range, [[buckets[0], buckets[2]], [buckets[1]], buckets], timezone), {
    labels: ["1988-10-29", "1988-10-30"],
    values: [[null, "9007199254740993.01"], ["2.00", null], ["2.00", "9007199254740993.01"]],
  });
  assert.equal(usageDayCost(buckets, "1988-10-30", "total_cost", timezone), "0.00");
  assert.equal(usageDayCost(buckets, "1988-10-28", "actual_cost", timezone), null);
  buckets[2].metrics.actual_cost = null;
  assert.equal(usageDayCost(buckets, "1988-10-30", "actual_cost", timezone), null);
});

test("chart coordinates keep gaps while accessible amounts and Val retain native precision", () => {
  const exact = metrics.total_cost;
  const html = renderToStaticMarkup(createElement(LineChart, {
    labels: ["one", "gap", "gap2", "zero", "other", "six"],
    unit: " USD",
    series: [
      { name: "member", color: "red", values: [exact, null, null, "0", null, "1"] },
      { name: "other member", color: "blue", values: [null, null, null, null, "2", null] },
    ],
  }));
  assert.ok(html.includes(exact + " USD"));
  assert.ok(html.includes("gap 未知"));
  assert.ok(html.includes("zero 0 USD"));
  assert.equal((html.match(/fill="var\(--unk-soft\)"/g) ?? []).length, 1);
  assert.equal((html.match(/<path /g) ?? []).length, 4);
  assert.equal((html.match(/<circle /g) ?? []).length, 4);
  assert.ok(!/NaN|Infinity/.test(html));
  const exactHTML = renderToStaticMarkup(createElement(Val, { v: exact }));
  assert.ok(exactHTML.includes("<wbr"));
  assert.ok(exactHTML.replace(/<[^>]*>/g, "").includes(exact));
  assert.ok(renderToStaticMarkup(createElement(Val, { v: null })).includes("未知"));
});

test("an isolated reported zero draws a point and a zero-only cost axis", () => {
  const html = renderToStaticMarkup(createElement(LineChart, {
    labels: ["zero"],
    series: [{ name: "member", color: "red", values: ["0"] }],
  }));
  assert.match(html, /<text [^>]*text-anchor="end"[^>]*>0<\/text>/);
  assert.equal((html.match(/text-anchor="end"/g) ?? []).length, 1);
  assert.match(html, /<circle [^>]*cy="236"/);
});

test("window proxy validates echoed bounds and never substitutes an unwindowed view or retries", async () => {
  const config = { publicOrigin: "https://pool.example", backendOrigin: "http://127.0.0.1:18765", allowLoopbackHTTP: true };
  const request = () => new Request(config.publicOrigin + "/api/v1/participants/usage/window", { method: "POST", headers: { Origin: config.publicOrigin, "Content-Type": "application/json" }, body: "{}" });
  let calls = 0;
  const success = await proxyAPI(request(), config, async (url) => { calls++; assert.equal(String(url), config.backendOrigin + "/api/v1/participants/usage/window"); return Response.json(view(0)); });
  assert.equal(success.status, 200);
  const invalid = view(0); delete invalid.query_start_at; delete invalid.query_end_at;
  assert.equal((await proxyAPI(request(), config, async () => Response.json(invalid))).status, 502);
  const failed = await proxyAPI(request(), config, async () => { calls++; throw new TypeError("lost read"); });
  assert.equal(failed.status, 502);
  assert.equal(calls, 2);
});

test("recorded usage continuation preserves participant and authority scope", async () => {
  const basis = "a".repeat(64), signal = new AbortController().signal;
  for (const variant of ["matching", "authority", "participant", "timezone"] as const) {
    const read: Parameters<typeof readRecordedUsagePage>[0] = async input => {
      assert.equal(input.participant_id, id(3));
      assert.equal(input.after, "9.9");
      const result = historyView(1);
      assert.ok(result.history);
      if (variant === "authority") result.history.authority_revision = "8";
      if (variant === "timezone") result.history.timezone = "Asia/Taipei";
      if (variant === "participant") result.groups[0].participant_id = id(4);
      return { view: result, basis, missing_accounts: [] };
    };
    const page = readRecordedUsagePage(read, accounts, window, { ...settings, authority: "7" }, id(3), { after: "9.9", basis }, signal);
    if (variant === "matching") assert.equal((await page).records[0]?.fact.id, "10");
    else await assert.rejects(page, /scope changed/);
  }
});
