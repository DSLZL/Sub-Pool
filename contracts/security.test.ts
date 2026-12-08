import assert from "node:assert/strict";
import { test } from "node:test";
import { createSecurityClient } from "./client";
import { loginPage, managementEvent, networkComparison, requestSource } from "./security";

const id = "A".repeat(22);
const stamp = "2026-11-06T00:00:00Z";
const source = { ip: "203.0.113.1", peer_ip: "127.0.0.1", kind: "trusted_forwarded" };

test("security schemas distinguish untrusted reports, legacy sources and uncertain operations", () => {
  assert.ok(requestSource.safeParse(source).success);
  assert.ok(requestSource.safeParse({ ip: null, peer_ip: null, kind: "legacy" }).success);
  assert.equal(requestSource.safeParse({ ...source, kind: "peer" }).success, false);
  assert.equal(requestSource.safeParse({ ...source, ip: "not-an-ip" }).success, false);
  assert.ok(networkComparison.safeParse({ reported_ip: "203.0.113.2", trusted: false, server_source: source }).success);
  assert.equal(networkComparison.safeParse({ reported_ip: "203.0.113.2", trusted: true, server_source: source }).success, false);
  const entry = { id: "1", operation_id: id, occurred_at: stamp, actor_id: id, task_id: null, action: "fixture.apply", outcome: "unknown",
    target_type: "account", target_id: id, target_revision: null, source_id: null };
  assert.ok(managementEvent.safeParse(entry).success);
  assert.equal(managementEvent.safeParse({ ...entry, task_id: "worker" }).success, false);
  assert.equal(managementEvent.safeParse({ ...entry, raw_error: "private" }).success, false);
  assert.ok(loginPage.safeParse({ events: [], next_after: null, counts: { success: "0", failure: "0", limited: "0", blocked: "0" } }).success);
});

test("security client keeps nanosecond ranges, rejects unsafe reports and never replays mutations", async () => {
  let calls = 0;
  const client = createSecurityClient("https://pool.test", async () => { calls++; throw new TypeError("Connection lost"); });
  await assert.rejects(client.updateSource({ ip: "203.0.113.1", revision: "0", blocked: true }));
  assert.equal(calls, 1);
  await assert.rejects(client.compareNetwork({ reported_ip: "invalid", consent: true }));
  assert.equal(calls, 1);
  await assert.rejects(client.loginAudit({ from: "2026-11-06T00:00:00.000000001Z", until: "2026-11-06T00:00:00.000000002Z", after: "0", limit: 1, outcome: "all" }));
  assert.equal(calls, 2);
  await assert.rejects(client.loginAudit({ from: "2026-11-06T00:00:00.000000002Z", until: "2026-11-06T00:00:00.000000001Z", after: "0", limit: 1, outcome: "all" }));
  assert.equal(calls, 2);
});
