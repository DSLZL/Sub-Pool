import assert from "node:assert/strict";
import { test } from "node:test";
import { ORPCError } from "@orpc/client";
import type { ManagedAccount } from "@sub-pool/contracts/accounts";
import type { CapabilityCheck, ConnectionConfiguration, ConnectionWriteGrants, Discovery } from "@sub-pool/contracts/connection";
import { checkDetails, checkSummary, checkText, connectionFailure, displayTime, minutePlan, monitoringDraft, monitoringSave, readConnectionImpact, readDiscoveredPages, readManagedPages, sourceWriteAvailability } from "./connection-data";

const id = "a".repeat(21) + "A", other = "b".repeat(21) + "A", stamp = "2026-11-06T01:02:03Z";

test("lost reads and writes keep distinct guidance and the request ID", () => {
  const suffix = " 请求编号 " + "a".repeat(32);
  const lost = new Error("offline" + suffix);
  assert.equal(connectionFailure(lost, "read").text, "读取失败" + suffix);
  assert.equal(connectionFailure(lost).text, "核对原操作。" + suffix);
});

test("weekly issuance uses only declared reasons and statuses", () => {
  const error = (code: string, status: number, data: unknown) => new ORPCError(code, { status, data, defined: true });
  const blocked = { retry_at: null, reason: "AFFILIATE_REBATE_ACTIVE" };
  assert.deepEqual(connectionFailure(error("WEEKLY_ISSUANCE_BLOCKED", 409, blocked)), {
    status: 409, reason: "AFFILIATE_REBATE_ACTIVE", text: "Sub2API 已开启管理员充值返利，暂无法发放。",
  });
  assert.equal(connectionFailure(error("WEEKLY_ISSUANCE_UNAVAILABLE", 503, { retry_at: null, reason: "UPSTREAM_BUSY" })).reason, "UPSTREAM_BUSY");
  assert.equal(connectionFailure(error("WEEKLY_ISSUANCE_BLOCKED", 503, blocked)).status, 0);
  assert.equal(connectionFailure(error("WEEKLY_ISSUANCE_BLOCKED", 409, { ...blocked, detail: "untrusted" })).reason, undefined);
  assert.equal(connectionFailure(error("WEEKLY_ISSUANCE_UNAVAILABLE", 503, blocked)).reason, undefined);
  assert.equal(connectionFailure(error("CONFLICT", 409, { retry_at: null })).status, 409);
  assert.deepEqual(connectionFailure(error("RECALCULATION_UNAVAILABLE", 409, { retry_at: null, reason: "MONITORING_DISABLED" })), {
    status: 409, reason: "MONITORING_DISABLED", text: "定时采集已关闭，请先开启定时采集。",
  });
  assert.equal(connectionFailure(error("RECALCULATION_UNAVAILABLE", 409, blocked)).status, 0);
});

test("navigation uses the current source grant and fails closed on connection or deployment gates", () => {
  const connection: ConnectionConfiguration = {
    revision: "3", source_id: id, base_url: "https://source.test", credential_set: true,
    credential_kind: "bearer", secret_storage_available: true, saved_at: stamp, diagnostic: null,
  };
  const active = {
    id: "1", granted_by: other, granted_at: stamp, confirmation_sha256: "a".repeat(64), revoked_by: null, revoked_at: null,
  };
  const grants: ConnectionWriteGrants = {
    source_id: id, connection_revision: "3", upstream_writes_disabled: false,
    confirmation_text: "确认当前来源的生产写入", confirmation_sha256: active.confirmation_sha256,
    grants: [{ capability: "pricing", grant: active }, { capability: "scheduling", grant: null }, { capability: "wallet", grant: null }],
  };
  assert.equal(sourceWriteAvailability(connection, grants, "pricing"), "authorized");
  assert.equal(sourceWriteAvailability(connection, grants, "scheduling"), "closed");
  assert.equal(sourceWriteAvailability(connection, { ...grants, upstream_writes_disabled: true }, "pricing"), "closed");
  assert.equal(sourceWriteAvailability({ ...connection, credential_set: false, credential_kind: null }, grants, "pricing"), "closed");
  assert.equal(sourceWriteAvailability(connection, { ...grants, grants: grants.grants.map(entry => entry.capability === "pricing"
    ? { ...entry, grant: { ...active, revoked_by: other, revoked_at: stamp } } : entry) }, "pricing"), "closed");
  assert.equal(sourceWriteAvailability(connection, { ...grants, source_id: other }, "pricing"), "unknown");
  assert.equal(sourceWriteAvailability(connection, { ...grants, connection_revision: "4" }, "pricing"), "unknown");
  assert.equal(sourceWriteAvailability(null, grants, "pricing"), "unknown");
});

test("short table time uses the saved zone and preserves loading and unavailable states", () => {
  const exact = "2026-01-02T01:02:03.123456789Z";
  assert.equal(displayTime(exact, "America/New_York", "short"), "01-01 20:02");
  assert.equal(displayTime(exact, null, "short"), "01-02 01:02");
  assert.equal(displayTime(exact, undefined, "short"), "读取时区…");
  assert.equal(displayTime(null, "Asia/Tokyo", "short"), "暂无记录");
  assert.equal(displayTime("invalid", "UTC", "short"), "时间不可用");
  assert.match(displayTime(exact, "America/New_York"), /20:02:03 · America\/New_York$/);
});

test("diagnostics display readable versions and live mode probe feedback", () => {
  const version: CapabilityCheck = { id: "version.read", state: "available", reason: "VERSION_UNVERIFIED", http_status: 200, latency_ms: 5 };
  assert.equal(checkSummary(version, "0.2.24"), "Sub2API 版本 0.2.24");
  assert.equal(checkDetails(version), "HTTP 200 · 5 ms");
  assert.equal(checkText(version, "0.2.24"), "Sub2API 版本 0.2.24 · HTTP 200 · 5 ms");
  assert.match(checkText(version), /^读取已验证/);
  assert.equal(checkSummary({ ...version, reason: "VERIFIED_READ" }, "dev-preview+local"), "Sub2API 版本 dev-preview+local");
  assert.match(checkText({ ...version, id: "run_mode", reason: "MODE_PROBE_REQUIRED", state: "unverified" }), /重新测试连接/);
  assert.match(checkText({ ...version, id: "run_mode", reason: "MODE_PROBE_EMPTY", state: "failed" }), /未返回模型/);
  const denied = { ...version, id: "accounts.read", state: "failed", http_status: null, latency_ms: null } as const;
  assert.match(checkText({ ...denied, reason: "UPSTREAM_BUDGET_UNAVAILABLE" }), /稍后重试/);
  assert.match(checkText({ ...denied, reason: "UPSTREAM_BUDGET_CONFIGURATION" }), /核对配置/);
});

test("capability details preserve write evidence while the summary describes the result", () => {
  const write: CapabilityCheck = {
    id: "wallet.write", state: "available", reason: "VERIFIED_WRITE", http_status: null, latency_ms: null,
    evidence: { upstream_id: "21", verified_at: stamp },
  };
  assert.equal(checkSummary(write), "写入已验证");
  assert.equal(checkDetails(write), `用户 #21 · ${displayTime(stamp, "UTC")}`);
  assert.equal(checkDetails({
    id: "wallet.write", state: "unverified", reason: "WRITE_EVIDENCE_REQUIRED", http_status: null, latency_ms: null,
  }), "");
});

test("all monitoring preferences round-trip exact saved seconds and submit the current revision", () => {
  const policy = { revision: "7", enabled: false, interval_seconds: 601, stale_after_seconds: 1801,
    refresh_on_change: false, near_reset_enabled: false, near_reset_lead_seconds: 731,
    near_reset_interval_seconds: 61, stale_warnings_enabled: true, saved_at: stamp };
  const { saved_at: _savedAt, ...input } = policy;
  assert.deepEqual(monitoringSave(policy, monitoringDraft(policy)), input);
  const draft = monitoringDraft({ ...policy, usage_enabled: false, usage_interval_seconds: 307 });
  const preview = minutePlan(draft);
  assert.equal(monitoringSave(policy, draft).usage_interval_seconds, 307);
  assert.deepEqual(monitoringSave(policy, preview), { ...input, interval_seconds: 60, usage_enabled: false,
    usage_interval_seconds: 60, near_reset_interval_seconds: 60 });
  assert.equal(minutePlan({ ...draft, stale: "0.5" }).stale, "1");
  const edited = monitoringSave(policy, { ...monitoringDraft(policy), enabled: true, interval: "5", stale: "15",
    refreshOnChange: true, boost: true, nearLead: "12", nearInterval: "1", staleWarnings: false });
  assert.deepEqual(edited, { revision: "7", enabled: true, interval_seconds: 300, stale_after_seconds: 900,
    refresh_on_change: true, near_reset_enabled: true, near_reset_lead_seconds: 720,
    near_reset_interval_seconds: 60, stale_warnings_enabled: false });
});

test("monitoring preference inputs reject invalid units and coupled limits before dispatch", () => {
  const policy = { revision: "7", enabled: false, interval_seconds: 300, stale_after_seconds: 1800,
    refresh_on_change: false, near_reset_enabled: false, near_reset_lead_seconds: 600,
    near_reset_interval_seconds: 60, stale_warnings_enabled: true, saved_at: stamp };
  const draft = monitoringDraft(policy);
  for (const field of ["interval", "stale", "nearLead", "nearInterval"] as const) {
    for (const value of ["", " ", "bad", "1e2", "Infinity", "-1", "0", "0.333", "1.001"]) {
      assert.throws(() => monitoringSave(policy, { ...draft, [field]: value }));
    }
  }
  for (const change of [{ nearInterval: "6" }, { stale: "4" }, { nearLead: "1441" }, { interval: "1441" }, { stale: "10081" }]) {
    assert.throws(() => monitoringSave(policy, { ...draft, ...change }));
  }
  assert.equal(monitoringSave(policy, { ...draft, interval: "1", nearInterval: "1" }).near_reset_interval_seconds, 60);
});
const read: CapabilityCheck = { id: "accounts.read", state: "available", reason: "VERIFIED_READ", http_status: 200, latency_ms: 0 };
const account: ManagedAccount = {
  id, revision: "1", source_id: id, upstream_id: "1", name: "Local", monitoring: true, source_mode: "passive", source_current: true,
  identity_state: "verified", connection_available: true, observed_connection_revision: "1", collection_state: "awaiting_collector", read,
  snapshot: { account: { upstream_id: "1", name: "Remote", platform: "openai", type: "oauth", status: "active", schedulable: true,
    eligibility: "unverified", reason: "RESOURCE_IDENTITY_UNVERIFIED" },
  runtime: { last_used_at: null, rate_limited_at: null, rate_limit_reset_at: null, overload_until: null, temp_unschedulable_until: null, error_present: null } },
  last_attempt_at: stamp, observed_at: stamp, created_at: stamp, saved_at: stamp,
};

test("source-change impact accepts only the exact saved source and configuration revision", async () => {
  const config = { revision: "3", source_id: id, base_url: "https://source.test", credential_set: false,
    credential_kind: null, secret_storage_available: true, saved_at: stamp, diagnostic: null };
  const impact = { revision: "3", source_id: id, checked_at: stamp, managed_accounts: "9007199254740993",
    participant_bindings: "0", dispatch_open: "1", pricing_open: "2", wallet_rejected: "0", wallet_unconfirmed: "3" };
  assert.deepEqual(await readConnectionImpact(async () => impact, config), impact);
  for (const change of [{ revision: "2" }, { source_id: other }, { source_id: null }]) {
    await assert.rejects(readConnectionImpact(async () => ({ ...impact, ...change }), config));
  }
  await assert.rejects(readConnectionImpact(async () => { throw new Error("lost response"); }, config));
  let finish: (value: typeof impact) => void = () => { throw new Error("read has not started"); };
  const held = readConnectionImpact(() => new Promise(resolve => { finish = resolve; }), config);
  finish({ ...impact, revision: "4" });
  await assert.rejects(held);
});

test("managed account reads require every page and one connection revision", async () => {
  const cursors: string[] = [];
  const result = await readManagedPages(async after => {
    cursors.push(after);
    return { accounts: [{ ...account, id: after ? other : id }], next_after: after ? null : id, connection_revision: "1" };
  }, "1");
  assert.deepEqual(cursors, ["", id]); assert.equal(result.length, 2);
  await assert.rejects(readManagedPages(async () => ({ accounts: [account], next_after: id, connection_revision: "1" }), "1"));
  await assert.rejects(readManagedPages(async () => ({ accounts: [], next_after: null, connection_revision: "2" }), "1"));
  await assert.rejects(readManagedPages(async after => { if (after) throw new Error("second page lost"); return { accounts: [account], next_after: id, connection_revision: "1" }; }, "1"));
});

test("discovery never exposes a denied second page, changing coverage or an incomplete list", async () => {
  const base: Discovery = { source_id: id, revision: "1", page: 1, total: "2", next_page: 2, accounts: [account.snapshot.account], read };
  const complete = await readDiscoveredPages(async page => page === 1 ? base : { ...base, page, next_page: null, accounts: [{ ...account.snapshot.account, upstream_id: "2" }] }, id, "1");
  assert.equal(complete.accounts.length, 2);
  const partial = await readDiscoveredPages(async page => page === 1 ? base : { ...base, page, total: null, next_page: null, accounts: [], read: { ...read, state: "denied", reason: "FORBIDDEN", http_status: 403 } }, id, "1");
  assert.deepEqual(partial.accounts, []); assert.equal(partial.read.reason, "FORBIDDEN");
  for (const change of [{ source_id: other }, { revision: "2" }, { total: "3" }, { next_page: null }, { page: 2 }]) {
    await assert.rejects(readDiscoveredPages(async () => ({ ...base, ...change }), id, "1"));
  }
  const empty = await readDiscoveredPages(async () => ({ ...base, total: "0", next_page: null, accounts: [] }), id, "1");
  assert.deepEqual(empty.accounts, []); assert.equal(empty.read.state, "available");
});

test("connection feedback trusts defined codes and preserves zero, unknown time and display timezone", () => {
  const denied = connectionFailure(new ORPCError("SOURCE_BLOCKED", { defined: true, status: 403, message: "PRIVATE_BODY", data: { retry_at: null } }));
  assert.equal(denied.status, 403); assert.ok(!denied.text.includes("PRIVATE_BODY"));
  assert.equal(connectionFailure(new ORPCError("CONFLICT", { defined: true, status: 500, data: { retry_at: null } })).status, 0);
  assert.equal(connectionFailure(new TypeError("PRIVATE_SECRET")).status, 0);
  assert.match(checkText(read), /0 ms/);
  assert.equal(displayTime(null, "UTC"), "暂无记录");
  assert.match(displayTime(stamp, null), /UTC/);
  assert.match(displayTime(stamp, "Asia/Tokyo"), /Asia\/Tokyo/);
  assert.match(displayTime(stamp, "Asia/Tokyo", false), /10:02:03$/);
  assert.equal(displayTime(stamp, undefined, false), "读取时区…");
  assert.match(displayTime(stamp, "invalid/display-zone"), /2026-11-06T01:02:03Z.*UTC/);
});

test("a verified observation range rejection is a definite conflict while malformed or unknown replies remain unresolved", () => {
  const options = { defined: true, status: 409, message: "PRIVATE_BODY", data: { retry_at: null } };
  const rejected = connectionFailure(new ORPCError("OBSERVATION_RANGE_UNVERIFIED", options));
  assert.equal(rejected.status, 409);
  assert.match(rejected.text, /周期不符/);
  assert.ok(!rejected.text.includes("PRIVATE_BODY"));
  for (const error of [
    new ORPCError("OBSERVATION_RANGE_UNVERIFIED", { ...options, status: 500 }),
    new ORPCError("OBSERVATION_RANGE_UNVERIFIED", { ...options, defined: false }),
    new ORPCError("OBSERVATION_RANGE_UNVERIFIED", { ...options, data: { retry_at: "PRIVATE_BODY" } }),
  ]) {
    assert.equal(connectionFailure(error).status, 0);
  }
});
