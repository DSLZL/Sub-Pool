import assert from "node:assert/strict";
import { test } from "node:test";
import { proxyAPI } from "./api-proxy";

const config = { backendOrigin: "http://127.0.0.1:8081", publicOrigin: "https://pool.example", allowLoopbackHTTP: true };
const cookie = "__Host-sub_pool_session=" + "A".repeat(43), id = "A".repeat(21) + "Q";
const list = { connection_revision: "3", authority_revision: "1", accounts: [{ id, revision: "2", name: "Root", source_id: id, source_current: true }], next_after: null };
const input = { id, revision: "2", source_id: id, connection_revision: "3" };
const observation = { ...input, authority_revision: "1", checked_at: "2026-11-08T00:00:00Z", configured_schedulable: false, native_status: "disabled", read: { id: "dispatch.account.read", state: "available", reason: "VERIFIED_READ", http_status: 200, latency_ms: 1 } };
const request = (path = "list", body: object = { after: "", search: "", limit: 100 }) => new Request(config.publicOrigin + "/api/v1/dispatch/" + path, { method: "POST", headers: { Origin: config.publicOrigin, "Content-Type": "application/json", Cookie: "unrelated=private; " + cookie, Authorization: "private-browser", "x-api-key": "private-key" }, body: JSON.stringify(body) });

test("dispatch proxy returns both validated reads unchanged", async () => {
  let calls = 0;
  const result = await proxyAPI(request(), config, async (target, init) => {
    calls++; assert.deepEqual(await new Request(target, init).json(), { after: "", search: "", limit: 100 });
    return Response.json(list);
  });
  assert.equal(result.status, 200); assert.equal(result.headers.get("cache-control"), "no-store"); assert.deepEqual(await result.json(), list); assert.equal(calls, 1);
  const detail = await proxyAPI(request("account", input), config, async () => { calls++; return Response.json(observation); });
  assert.equal(detail.status, 200); assert.equal((await detail.json()).configured_schedulable, false); assert.equal(calls, 2);
});

test("dispatch proxy rejects capability fields, inconsistent unknown, raw fields and cookies without replay", async () => {
  for (const bad of [{ ...observation, can_pause: false }, { ...observation, can_restore: true }, { ...observation, authority_revision: "0" }, { ...observation, configured_schedulable: null }, { ...observation, read: { ...observation.read, state: "failed", reason: "ACCOUNT_IDENTITY_CHANGED" } }, { ...observation, credentials: "private" }]) {
    let calls = 0; const result = await proxyAPI(request("account", input), config, async () => { calls++; return Response.json(bad); }); assert.equal(result.status, 502); assert.equal(calls, 1);
  }
  const partial = { ...observation, configured_schedulable: null, native_status: null, read: { ...observation.read, state: "denied", reason: "FORBIDDEN", http_status: 403 } };
  assert.equal((await proxyAPI(request("account", input), config, async () => Response.json(partial))).status, 200);
  assert.equal((await proxyAPI(request(), config, async () => Response.json(list, { headers: { "Set-Cookie": cookie } }))).status, 502);
  for (const [code, status] of [["CONNECTION_NOT_CONFIGURED", 409], ["SECRET_STORAGE_UNAVAILABLE", 503]] as const) {
    let calls = 0; const result = await proxyAPI(request("account", input), config, async () => { calls++; return Response.json({ defined: true, code, status, message: "private-native-error", data: { retry_at: null } }, { status }); });
    assert.equal(result.status, status); assert.equal(JSON.stringify(await result.json()).includes("private-native-error"), false); assert.equal(calls, 1);
  }
});
