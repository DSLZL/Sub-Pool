import assert from "node:assert/strict";
import { test } from "node:test";
import { accountModels, managedAccount, managedView } from "./accounts";
import { createAccountsClient } from "./client";

const id = "a".repeat(21) + "A";
const stamp = "2026-11-06T00:00:00Z";
const read = { id: "accounts.read", state: "available", reason: "VERIFIED_READ", http_status: 200, latency_ms: 1 };
const initial = {
  id, revision: "1", source_id: id, upstream_id: "1", name: "Local", monitoring: true, source_mode: "active", source_current: true,
  connection_available: true, observed_connection_revision: "1",
  identity_state: "unverified", collection_state: "unverified", read,
  snapshot: { account: { upstream_id: "1", name: "Remote", platform: "openai", type: "oauth", status: "active", schedulable: true,
    eligibility: "unverified", reason: "RESOURCE_IDENTITY_UNVERIFIED" },
  runtime: { last_used_at: null, rate_limited_at: null, rate_limit_reset_at: null, overload_until: null, temp_unschedulable_until: null, error_present: null } },
  last_attempt_at: stamp, observed_at: stamp, created_at: stamp, saved_at: stamp,
};

test("managed schemas retain unknown facts and reject identity or access overclaims", () => {
  assert.ok(managedAccount.safeParse(initial).success);
  assert.equal(managedView.safeParse({ account: initial, connection_revision: "2" }).success, false);
  assert.ok(managedView.safeParse({ account: { ...initial, collection_state: "connection_changed" }, connection_revision: "2" }).success);
  assert.ok(managedView.safeParse({ account: { ...initial, connection_available: false, collection_state: "connection_unavailable" }, connection_revision: "2" }).success);
  for (const value of [{ ...initial, resource_fingerprint: "private" }, { ...initial, collection_state: "awaiting_collector" },
    { ...initial, upstream_id: "2" }, { ...initial, identity_state: "verified" }]) {
    assert.equal(managedAccount.safeParse(value).success, false);
  }
  const models = { account_id: id, source_id: id, connection_revision: "1", checked_at: stamp, models: [], mapping: [], passthrough: null,
    mapping_mode: "empty", access_proven: false, account_read: read, catalog_read: read };
  assert.ok(accountModels.safeParse(models).success);
  assert.equal(accountModels.safeParse({ ...models, access_proven: true }).success, false);
});

test("accounts client validates both directions and never replays uncertain local writes", async () => {
  let calls = 0;
  const client = createAccountsClient("https://example.test", async () => { calls++; throw new TypeError("Connection lost"); });
  await assert.rejects(client.update({ id, revision: "1", name: "Local", monitoring: false, source_mode: "active" }));
  assert.equal(calls, 1);
  await assert.rejects(client.update({ id, revision: "1", name: "", monitoring: false, source_mode: "active" }));
  assert.equal(calls, 1);
  const extra = createAccountsClient("https://example.test", async () => Response.json({ account: { ...initial, credentials: "never" }, connection_revision: "1" }));
  await assert.rejects(extra.get({ id }));
});
