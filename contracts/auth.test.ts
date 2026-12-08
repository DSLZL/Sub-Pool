import assert from "node:assert/strict";
import { test } from "node:test";
import { ORPCError } from "@orpc/client";
import { session } from "./auth";
import { createAuthClient, createUsersClient, observePasswordChangeRequired } from "./client";

const sample = {
  user: { id: "a".repeat(22), username: "admin", role: "admin", revision: "1" },
  created_at: "2026-11-01T01:00:00Z", idle_expires_at: "2026-11-01T09:00:00Z",
  absolute_expires_at: "2026-11-08T01:00:00Z", server_time: "2026-11-01T02:00:00Z",
};

test("auth contract rejects malformed identity, secret additions and invalid deadlines", () => {
  assert.ok(session.safeParse(sample).success);
  assert.ok(session.safeParse({ ...sample, must_change_password: true }).success);
  assert.ok(session.safeParse({ ...sample,
    created_at: "2026-11-01T01:00:00.000000001Z", server_time: "2026-11-01T01:00:00.000000002Z",
    idle_expires_at: "2026-11-01T01:00:00.000000003Z",
  }).success);
  for (const value of [
    { ...sample, token: "secret" }, { ...sample, must_change_password: "true" }, { ...sample, user: { ...sample.user, role: "owner" } },
    { ...sample, user: { ...sample.user, revision: 1 } },
    { ...sample, idle_expires_at: sample.server_time },
    { ...sample, absolute_expires_at: sample.created_at },
    { ...sample, server_time: "2026-02-30T00:00:00Z" },
    { ...sample, created_at: "2026-11-01T09:00:00+08:00" },
  ]) assert.equal(session.safeParse(value).success, false);
});

test("auth client validates responses and never replays a failed mutation", async () => {
  for (const origin of ["https://user:secret@example.com", "https://example.com/", "http://example.com", "https://example.com?x=1"]) {
    assert.throws(() => createAuthClient(origin));
  }
  let calls = 0;
  const client = createAuthClient("https://example.test", async (_request, init) => {
    calls++;
    assert.equal(init?.redirect, "error");
    assert.equal(init?.cache, "no-store");
    throw new TypeError("Connection lost");
  });
  await assert.rejects(client.logout({}));
  assert.equal(calls, 1);
  const invalid = createAuthClient("https://example.test", async () => Response.json({ ...sample, token: "secret" }));
  await assert.rejects(invalid.current({}));
  const denied = createAuthClient("https://example.test", async () => Response.json({
    defined: true, code: "UNAUTHORIZED", status: 401, message: "Rejected", data: { retry_at: null },
  }, { status: 401 }));
  await assert.rejects(denied.current({}), error => error instanceof ORPCError && error.defined && error.status === 401);
});

test("shared client observes only the defined password-change denial without replay", async () => {
  const origins: string[] = [];
  const unsubscribe = observePasswordChangeRequired(origin => origins.push(origin));
  const body = { defined: true, code: "PASSWORD_CHANGE_REQUIRED", status: 403, message: "Rejected", data: { retry_at: null } };
  let calls = 0;
  const client = createUsersClient("https://example.test", async () => {
    calls++;
    return Response.json(calls === 1 ? { ...body, defined: false } : body, { status: 403 });
  });
  try {
    await assert.rejects(client.access({}));
    await assert.rejects(client.access({}));
    assert.equal(calls, 2);
    assert.deepEqual(origins, ["https://example.test"]);
  } finally { unsubscribe(); }
});
