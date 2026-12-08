import assert from "node:assert/strict";
import { test } from "node:test";
import { ORPCError } from "@orpc/client";
import { access, grants, managedUser } from "./users";
import { createUsersClient } from "./client";

const id = "a".repeat(21) + "A";
const sample = {
  id, username: "reader", role: "user", revision: "1", enabled: true,
  created_at: "2026-11-01T01:00:00Z", features: ["usage"], account_ids: [id], participant_ids: [],
  feature_count: 1, account_count: 1, participant_count: 0, last_login_at: null,
};
test("users schemas validate role, exclude secrets and reject ambiguous scopes", () => {
  assert.ok(managedUser.safeParse(sample).success);
  assert.ok(managedUser.safeParse({ ...sample, role: "admin" }).success);
  for (const value of [
    { ...sample, role: "owner" }, { ...sample, password_hash: "secret" },
    { ...sample, current_password: "secret" },
    { ...sample, features: ["users"] }, { ...sample, account_ids: [id, id] },
    { ...sample, account_ids: null }, { ...sample, participant_ids: ["a".repeat(22)] },
    { ...sample, revision: "9223372036854775808" },
  ]) assert.equal(managedUser.safeParse(value).success, false);
  assert.equal(grants.safeParse({ features: [], account_ids: [], participant_ids: [] }).success, true);
  assert.equal(access.safeParse({ user: { id, username: "reader", role: "user", revision: "1" },
    all_data: true, features: [], account_ids: [], participant_ids: [] }).success, false);
});

test("users client validates inputs/results, preserves conflicts and never retries writes", async () => {
  let calls = 0;
  const client = createUsersClient("https://example.test", async () => {
    calls++;
    throw new TypeError("Connection lost after dispatch");
  });
  await assert.rejects(client.create({ username: "reader", password: "NewPassword123", enabled: true,
    features: [], account_ids: [], participant_ids: [] }));
  assert.equal(calls, 1);
  await assert.rejects(client.update({ ...sample, enabled: true, role: "admin" } as never));
  assert.equal(calls, 1);
  const invalid = createUsersClient("https://example.test", async () => Response.json({ ...sample, password: "secret" }));
  await assert.rejects(invalid.get({ id }));
  const conflict = createUsersClient("https://example.test", async () => Response.json({
    defined: true, code: "CONFLICT", status: 409, message: "Request could not be completed.", data: { retry_at: null },
  }, { status: 409 }));
  await assert.rejects(conflict.update({ id, revision: "1", username: "reader", enabled: true,
    features: [], account_ids: [], participant_ids: [], new_password: "" }), error => error instanceof ORPCError && error.defined && error.status === 409);
});
