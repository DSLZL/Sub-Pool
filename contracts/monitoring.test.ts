import assert from "node:assert/strict";
import { test } from "node:test";
import { ORPCError } from "@orpc/client";
import { accountObservation, collectionJob, collectionRun, defaultCollectionSeconds, monitoringConfig, monitoringOutputs, quotaSnapshot } from "./monitoring";
import { createMonitoringClient } from "./client";

const id = "a".repeat(21) + "A";
const timestamp = "2026-11-06T01:00:00Z";
const snapshot = { source_id: id, connection_revision: "1", account_revision: "1", source_mode: "passive", source_at: null,
  received_at: timestamp, windows: [{ kind: "short", duration_seconds: null, used_percent: "0", reset_at: null, reset_expired: false }] };
const counts = { queued: "0", running: "0", succeeded: "0", failed: "0", skipped: "0", conflict: "0", interrupted: "0" };

test("monitoring schemas preserve missing time, exact percentages and partial persisted outcomes", () => {
  assert.ok(quotaSnapshot.safeParse(snapshot).success);
  assert.equal(quotaSnapshot.safeParse({ ...snapshot, source_mode: "active" }).success, false);
  assert.equal(quotaSnapshot.safeParse({ ...snapshot, windows: [{ ...snapshot.windows[0], used_percent: 0 }] }).success, false);
  assert.equal(quotaSnapshot.safeParse({ ...snapshot, windows: [{ ...snapshot.windows[0], used_percent: "1e999999" }] }).success, false);
  assert.equal(quotaSnapshot.safeParse({ ...snapshot, credentials: "secret" }).success, false);
  assert.ok(quotaSnapshot.safeParse({ ...snapshot, windows: [{ ...snapshot.windows[0], used_percent: "99.123456789012345678" }] }).success);
  assert.ok(collectionRun.safeParse({ id: "1", reason: "manual", actor_id: id, created_at: timestamp, state: "completed",
    counts: { ...counts, succeeded: "1", failed: "1", skipped: "1" } }).success);
  assert.equal(collectionRun.safeParse({ id: "1", reason: "manual", actor_id: id, created_at: timestamp, state: "completed", counts: { ...counts, queued: "1" } }).success, false);
  assert.equal(collectionJob.safeParse({ id: "1", run_id: "1", account_id: id, source_id: id, connection_revision: "1", account_revision: "1",
    policy_revision: "1", source_mode: "passive", state: "succeeded", reason: "VERIFIED_PASSIVE_SNAPSHOT", queued_at: timestamp,
    started_at: timestamp, finished_at: null, retry_after: null, read: null }).success, false);
  const observation = { account_id: id, requested_mode: "passive", snapshot, latest_attempt: null, freshness: "unknown", stale_warning: true, next_scheduled_at: null };
  assert.ok(accountObservation.safeParse(observation).success);
  assert.equal(accountObservation.safeParse({ ...observation, freshness: "missing" }).success, false);
  assert.equal(monitoringConfig.safeParse({ revision: "1", enabled: false, interval_seconds: 300, stale_after_seconds: 60, refresh_on_change: true,
    near_reset_enabled: false, near_reset_lead_seconds: 600, near_reset_interval_seconds: 60, stale_warnings_enabled: true, saved_at: null }).success, false);
});

test("monitoring client rejects forged inputs/results and never replays a collection request", async () => {
  let calls = 0;
  const client = createMonitoringClient("https://example.test", async () => { calls++; throw new TypeError("connection lost after dispatch"); });
  await assert.rejects(client.collect({ source_id: id, connection_revision: "1", all: false, account_ids: [id] }));
  assert.equal(calls, 1);
  await assert.rejects(client.collect({ source_id: id, connection_revision: "1", all: true, account_ids: [id] }));
  assert.equal(calls, 1);
  const invalid = createMonitoringClient("https://example.test", async () => Response.json({ status: "ok", scope: "all_business" }));
  await assert.rejects(invalid.health({}));
  const blocked = createMonitoringClient("https://example.test", async () => Response.json({ defined: true, code: "SOURCE_BLOCKED", status: 403,
    message: "Request could not be completed.", data: { retry_at: null } }, { status: 403 }));
  await assert.rejects(blocked.account({ id }), error => error instanceof ORPCError && error.defined && error.status === 403);
});

test("monitoring status keeps historical success distinct from latest failure and planned time", async () => {
  const status = { enabled: true, worker_seen_at: null, worker_recent: false, next_scheduled_at: timestamp,
    last_success_at: timestamp, latest_run: { id: "10", reason: "scheduled", actor_id: null,
      created_at: timestamp, state: "completed", counts: { ...counts, failed: "1" } },
    active_available: false, active_reason: "ACTIVE_QUERY_SIDE_EFFECT" };
  const client = createMonitoringClient("https://example.test", async () => Response.json(status));
  assert.deepEqual(await client.status({}), status);
  assert.ok(monitoringOutputs.status.safeParse({ ...status, enabled: false, next_scheduled_at: null }).success);
  assert.equal(monitoringOutputs.status.safeParse({ ...status, enabled: false }).success, false);
  assert.equal(monitoringOutputs.status.safeParse({ ...status, worker_recent: true }).success, false);
  assert.equal(monitoringOutputs.status.safeParse({ ...status, last_success_at: "yesterday" }).success, false);
  assert.equal(monitoringOutputs.status.safeParse({ ...status, latest_run: { ...status.latest_run, id: "9", state: "running" } }).success, false);
  const oldStatus = { ...status, next_scheduled_at: undefined };
  assert.equal(monitoringOutputs.status.safeParse(oldStatus).success, false);
  assert.equal(monitoringOutputs.status.safeParse({ ...status, secret: "private" }).success, false);
  const malformed = createMonitoringClient("https://example.test", async () => Response.json(oldStatus));
  await assert.rejects(malformed.status({}));
});

test("background status validates the exact five tasks, UTC plans and public error codes", async () => {
  const idle = { state: "disabled", last_run_at: null, next_run_at: null, last_error: null };
  const usage = { state: "scheduled", last_run_at: timestamp, next_run_at: timestamp, last_error: { at: timestamp, code: "UPSTREAM_ERROR" } };
  const output = {
    connection_revision: "2",
    config: { revision: "2", enabled: true, interval_seconds: 300, stale_after_seconds: 1800, refresh_on_change: true,
      near_reset_enabled: false, near_reset_lead_seconds: 600, near_reset_interval_seconds: 60, stale_warnings_enabled: true,
      usage_enabled: true, usage_interval_seconds: 300, saved_at: timestamp },
    monitoring: { enabled: true, worker_seen_at: null, worker_recent: false, next_scheduled_at: null,
      last_success_at: null, latest_run: null, active_available: false, active_reason: "ACTIVE_QUERY_SIDE_EFFECT" },
    tasks: { collection: idle, usage, wallet_notification: idle, estimate: idle, issuance: { ...idle, state: "unknown" } },
    notice: "defaults_enabled",
  };
  const client = createMonitoringClient("https://example.test", async () => Response.json(output));
  assert.deepEqual(await client.background({}), output);
  assert.equal(defaultCollectionSeconds, 60);
  assert.ok(monitoringConfig.safeParse({ ...output.config, interval_seconds: defaultCollectionSeconds, usage_interval_seconds: defaultCollectionSeconds }).success);
  const withUsage = (task: typeof usage) => ({ ...output, tasks: { ...output.tasks, usage: task } });
  assert.equal(monitoringOutputs.background.safeParse(withUsage({ ...usage, state: "unknown" })).success, false);
  assert.equal(monitoringOutputs.background.safeParse(withUsage({ ...usage, next_run_at: "2026-11-06T09:00:00+08:00" })).success, false);
  assert.equal(monitoringOutputs.background.safeParse(withUsage({ ...usage, last_error: { ...usage.last_error, code: "upstream body" } })).success, false);
  assert.equal(monitoringOutputs.background.safeParse({ ...output, tasks: { ...output.tasks, native_wallet_write: idle } }).success, false);
  assert.equal(monitoringOutputs.dismissNotice.safeParse({ notice: "pending" }).success, false);
});

test("active snapshots require strict simulated provenance and cannot qualify native active mode", () => {
  const simulation = { protocol: "sub-pool-simulator-v1", environment: "simulated", epoch: id };
  const active = { ...snapshot, source_mode: "active", simulation };
  assert.ok(quotaSnapshot.safeParse(active).success);
  for (const change of [undefined, null, { ...simulation, environment: "native" }, { ...simulation, epoch: "invalid" },
    { ...simulation, protocol: "future" }, { ...simulation, secret: "private" }]) {
    assert.equal(quotaSnapshot.safeParse({ ...active, simulation: change }).success, false);
  }
  assert.equal(quotaSnapshot.safeParse({ ...snapshot, simulation }).success, false);
  const status = { enabled: false, worker_seen_at: null, worker_recent: false, next_scheduled_at: null,
    last_success_at: null, latest_run: null, active_available: true, active_reason: "SIMULATED_PROTOCOL_ONLY" };
  assert.ok(monitoringOutputs.status.safeParse(status).success);
  assert.equal(monitoringOutputs.status.safeParse({ ...status, active_reason: "ACTIVE_QUERY_SIDE_EFFECT" }).success, false);
  assert.equal(monitoringOutputs.status.safeParse({ ...status, active_available: false }).success, false);
});
