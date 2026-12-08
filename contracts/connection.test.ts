import assert from "node:assert/strict";
import { test } from "node:test";
import { ORPCError } from "@orpc/client";
import { capabilityCheck, configuration, connectionImpact, connectionOutputs, diagnostic, discoveredAccount, discovery } from "./connection";
import { createConnectionClient } from "./client";

const id = "a".repeat(21) + "A";
const initial = {
  revision: "1", source_id: null, base_url: "", credential_set: false, credential_kind: null,
  secret_storage_available: true, saved_at: null, diagnostic: null,
};
test("write grant view distinguishes saved authority, revocation and emergency closure", () => {
  const hash = "ab".repeat(32);
  const grant = { id: "7", granted_by: id, granted_at: "2026-11-23T00:00:00Z",
    confirmation_sha256: hash, revoked_at: null, revoked_by: null };
  const view = { source_id: id, connection_revision: "2", upstream_writes_disabled: true,
    confirmation_text: "Review upstream risk.", confirmation_sha256: hash,
    grants: [{ capability: "pricing", grant }, { capability: "scheduling", grant: null }, { capability: "wallet", grant: null }] };
  const schema = connectionOutputs.writeGrants;
  assert.ok(schema.safeParse(view).success);
  const wallet_preflight = { checked_at: grant.granted_at, blocked_reason: "AFFILIATE_REBATE_ACTIVE" };
  assert.ok(schema.safeParse({ ...view, wallet_preflight }).success);
  assert.ok(schema.safeParse({ ...view, wallet_preflight: { ...wallet_preflight, blocked_reason: null } }).success);
  assert.equal(schema.safeParse({ ...view, wallet_preflight: { checked_at: null, blocked_reason: null } }).success, false);
  assert.equal(schema.safeParse({ ...view, wallet_preflight: { ...wallet_preflight, blocked_reason: "unknown" } }).success, false);
  assert.ok(schema.safeParse({ ...view, grants: [{ capability: "pricing",
    grant: { ...grant, revoked_at: "2026-11-23T01:00:00Z", revoked_by: id } }, ...view.grants.slice(1)] }).success);
  assert.equal(schema.safeParse({ ...view, source_id: null }).success, false);
  assert.equal(schema.safeParse({ ...view, grants: [view.grants[0], view.grants[0], view.grants[2]] }).success, false);
  assert.equal(schema.safeParse({ ...view, grants: [{ capability: "pricing", grant: { ...grant, revoked_by: id } }, ...view.grants.slice(1)] }).success, false);
});

test("connection output validates secret-free configuration and unknown discovery", () => {
  assert.ok(configuration.safeParse(initial).success);
  for (const value of [
    { ...initial, secret: "never" }, { ...initial, credential_set: true },
    { ...initial, source_id: id }, { ...initial, revision: 1 },
  ]) assert.equal(configuration.safeParse(value).success, false);
  assert.equal(discoveredAccount.safeParse({ upstream_id: "1", name: "a", platform: "openai", type: "oauth",
    status: "active", schedulable: true, eligibility: "available", reason: "RESOURCE_IDENTITY_UNVERIFIED" }).success, false);
  const failed = { revision: "2", source_id: id, page: 1, total: null, next_page: null, accounts: [],
    read: { id: "accounts.read", state: "denied", reason: "FORBIDDEN", http_status: 403, latency_ms: 1 } };
  assert.ok(discovery.safeParse(failed).success);
  assert.equal(discovery.safeParse({ ...failed, total: "0" }).success, false);
});

test("version reads, probe results and saved write evidence are independent", () => {
  const version = { id: "version.read", state: "available", reason: "VERSION_UNVERIFIED", http_status: 200, latency_ms: 0 };
  const other = ["health", "accounts.read", "usage.read", "wallet.read", "pricing.read", "management_auth", "quota.read",
    "wallet.write", "scheduling.write", "pricing.write"].map(id => ({
    id, state: "unverified", reason: id.endsWith(".write") ? "WRITE_NOT_PROBED" : "NOT_CONFIGURED", http_status: null, latency_ms: null,
  }));
  const jwtMode = { id: "run_mode", state: "available", reason: "VERIFIED_READ", http_status: 200, latency_ms: 1 };
  const preview = { checked_at: "2026-11-22T00:00:00Z", revision: "1", source_id: null, saved: false,
    version: "0.2.24", run_mode: "standard", checks: [version, jwtMode, ...other] };
  assert.ok(diagnostic.safeParse(preview).success);
  assert.ok(diagnostic.safeParse({ ...preview, version: "0.2.23",
    checks: [{ ...version, reason: "VERIFIED_READ" }, jwtMode, ...other] }).success);
  const qualified = { ...preview, version: "0.2.23",
    checks: [{ ...version, reason: "VERIFIED_READ" }, jwtMode, ...other.map(check => check.id === "usage.read"
      ? { ...check, reason: "NO_VISIBLE_RESOURCE", http_status: 200, latency_ms: 1 } : check)] };
  for (const usage_page_size of [100, 500, 1_000]) {
    assert.ok(diagnostic.safeParse({ ...qualified, usage_page_size }).success);
  }
  assert.equal(diagnostic.safeParse({ ...qualified, usage_page_size: 1_001 }).success, false);
  assert.equal(diagnostic.safeParse({ ...preview, usage_page_size: 1_000 }).success, false);
  assert.ok(diagnostic.safeParse({ ...preview, run_mode: null, checks: [version,
    { ...jwtMode, state: "unverified", reason: "MODE_REQUIRES_JWT", http_status: null, latency_ms: null }, ...other] }).success);
  assert.equal(diagnostic.safeParse({ ...preview, version: null }).success, false);
  const versionDenied = { ...version, state: "denied", reason: "FORBIDDEN", http_status: 403 };
  const noVersion = { ...preview, version: null, checks: [versionDenied, jwtMode, ...other] };
  assert.ok(diagnostic.safeParse(noVersion).success);
  const empty = { ...jwtMode, state: "failed", reason: "MODE_PROBE_EMPTY" };
  assert.ok(diagnostic.safeParse({ ...noVersion, run_mode: null, checks: [versionDenied, empty, ...other] }).success);
  assert.equal(capabilityCheck.safeParse({ ...empty, id: "version.read" }).success, false);
  assert.equal(capabilityCheck.safeParse({ ...empty, state: "available" }).success, false);
  const saved = (verified_at: string) => ({ ...noVersion, saved: true, source_id: id, checks: noVersion.checks.map(check =>
    check.id === "wallet.write" ? { ...check, state: "available", reason: "VERIFIED_WRITE",
      evidence: { upstream_id: "21", verified_at } } : check) });
  assert.ok(diagnostic.safeParse(saved("2026-11-22T00:00:00.000001Z")).success);
  assert.equal(diagnostic.safeParse(saved("2026-11-21T23:59:59.999999Z")).success, false);
  for (const change of [
    { id: "run_mode" }, { id: "wallet.write" }, { state: "failed" },
    { evidence: { upstream_id: "1", verified_at: preview.checked_at } },
  ]) assert.equal(capabilityCheck.safeParse({ ...version, ...change }).success, false);
});

test("restored connection rejection retains its declared code and never retries", async () => {
  let calls = 0;
  const client = createConnectionClient("https://example.test", async () => {
    calls++;
    return Response.json({ defined: true, code: "CONNECTION_REVERIFICATION_REQUIRED", status: 409,
      message: "Connection verification required", data: { retry_at: null } }, { status: 409 });
  });
  await assert.rejects(client.discover({ revision: "1", source_id: id, page: 1, search: "" }),
    error => error instanceof ORPCError && error.defined && error.code === "CONNECTION_REVERIFICATION_REQUIRED"
      && error.status === 409 && error.data.retry_at === null);
  assert.equal(calls, 1);
});

test("connection client rejects invalid inputs and extra secrets and never replays writes", async () => {
  let calls = 0;
  const client = createConnectionClient("https://example.test", async () => { calls++; throw new TypeError("Connection lost"); });
  await assert.rejects(client.save({ revision: "1", base_url: "https://upstream.test", credential_action: "replace", credential: "test-key", confirmation: "" }));
  assert.equal(calls, 1);
  await assert.rejects(client.save({ revision: "1", base_url: "https://upstream.test", credential_action: "keep", credential: "unexpected", confirmation: "" }));
  assert.equal(calls, 1);
  const extra = createConnectionClient("https://example.test", async () => Response.json({ ...initial, secret: "never" }));
  await assert.rejects(extra.get({}));
});

test("connection impact keeps exact local counts, null-source zero and strict secret-free output", async () => {
  const impact = { revision: "1", source_id: null, checked_at: "2026-11-14T01:02:03.123456Z",
    managed_accounts: "0", participant_bindings: "0", dispatch_open: "0", pricing_open: "0", wallet_rejected: "0", wallet_unconfirmed: "0" };
  assert.ok(connectionImpact.safeParse(impact).success);
  assert.ok(connectionImpact.safeParse({ ...impact, source_id: id, managed_accounts: "9223372036854775807" }).success);
  for (const change of [{ managed_accounts: "1" }, { secret: "PRIVATE" }, { checked_at: "later" }, { pricing_open: 0 },
    ...["-1", "00", "1.0", "1e2", "bad", "9223372036854775808"].map(value => ({ source_id: id, wallet_unconfirmed: value }))]) {
    assert.equal(connectionImpact.safeParse({ ...impact, ...change }).success, false);
  }
  let calls = 0;
  const client = createConnectionClient("https://example.test", async (input, init) => {
    calls++;
    const request = new Request(input, init);
    assert.equal(request.url, "https://example.test/api/v1/connection/impact"); assert.equal(request.method, "GET");
    assert.equal(request.cache, "no-store");
    return Response.json(impact);
  });
  assert.deepEqual(await client.impact({}), impact); assert.equal(calls, 1);
  const malformed = createConnectionClient("https://example.test", async () => Response.json({ ...impact, secret: "PRIVATE" }));
  await assert.rejects(malformed.impact({}));
});
test("capability state requires the matching scoped receipt", () => {
  const base = { http_status: null, latency_ms: null };
  const retained = { ...base, id: "pricing.write", state: "unverified", reason: "WRITE_NOT_PROBED" };
  const evidence = { upstream_id: "1", verified_at: "2026-11-18T00:00:00Z" };
  const write = { ...retained, state: "available", reason: "VERIFIED_WRITE", evidence };
  const quota = { ...base, id: "quota.read", state: "available", reason: "VERIFIED_PASSIVE_QUOTA", evidence: { ...evidence, account_revision: "1" } };
  for (const value of [retained, write, { ...write, id: "wallet.write" }, quota]) assert.equal(capabilityCheck.safeParse(value).success, true);
  for (const value of [
    { ...write, evidence: undefined }, { ...write, id: "wallet.write", evidence: undefined },
    { ...write, reason: "VERIFIED_READ" }, { ...quota, evidence }, { ...quota, id: "pricing.read" },
    { ...write, evidence: { ...evidence, upstream_id: "01" } },
  ]) assert.equal(capabilityCheck.safeParse(value).success, false);
});
