import assert from "node:assert/strict";
import { test } from "node:test";

import { createBackupsClient } from "./client";
import { backupArchive, backupFile, backupManifest, backupTables, backupsOutputs, backupsVersion, legacyBackupContent, restoreChecks, restorePlan } from "./backups";

const id = "AAAAAAAAAAAAAAAAAAAAAA";
const content = "SUB-POOL-PG-BACKUP/1\n" + "a".repeat(64) + "\n";
const manifest = () => ({
  format: "sub-pool-pg-v1", source_cutoff: "2026-11-08T01:00:00.123456Z", include_secrets: false, schema_fingerprint: "a".repeat(64), rows: "1",
  tables: backupTables.map(name => ({ name, rows: name === "auth_users" ? "1" : "0" })), excluded: ["auth_sessions", "backup_archives", "monitoring_worker", "restore_plans"],
});
const archive = () => ({ ...manifest(), id, kind: "export", created_at: "2026-11-08T01:00:01Z", actor_username: "administrator", file_sha256: "b".repeat(64), bytes: String(content.length) });
const plan = () => ({
  id, created_at: "2026-11-08T01:01:00Z", expires_at: "2026-11-08T01:11:00Z", state: "ready", reason: "READY", file_sha256: "b".repeat(64), target_basis: "c".repeat(64), before_archive_id: id, blockers: [],
  started_at: null as string | null, finished_at: null as string | null, reviewed_at: null as string | null, reviewed_by: null as string | null, source: manifest(),
});

test("backup metadata requires complete table counts and explicit runtime exclusions", () => {
  assert.equal(backupsVersion, "backup-v2"); assert.equal(backupManifest.parse(manifest()).tables.length, 59);
  const beforeCycleResolutions = ["weekly_wallet_cycle_resolutions"];
  const beforeRecommendations = [...beforeCycleResolutions, "weekly_wallet_recommendations"];
  const beforeIssuance = [...beforeRecommendations, "weekly_wallet_issuance_phases", "weekly_wallet_issuances"];
  const beforeNativeFinancial = [...beforeIssuance, "native_wallet_financial_samples"];
  const beforeGroups = [...beforeNativeFinancial, "weekly_wallet_groups"];
  const beforeGrants = [...beforeGroups, "upstream_write_grants"];
  const beforeUsage = [...beforeGrants, "usage_day_jobs"];
  const beforeWallet = [...beforeUsage, "weekly_wallet_allocations"];
  const beforeWeekly = [...beforeWallet, "native_weekly_estimates"];
  const temporary = [...beforeWeekly, "temporary_events", "temporary_exits", "temporary_rounds"];
  for (const removed of [beforeCycleResolutions, beforeRecommendations, beforeIssuance, beforeNativeFinancial, beforeGroups, beforeGrants, beforeUsage, beforeWallet, beforeWeekly, ...[[], ["wallet_automation"], ["wallet_automation", "wallet_application_results"], ["wallet_automation", "wallet_application_results", "pricing_changes", "pricing_events"], ["wallet_automation", "wallet_application_results", "pricing_changes", "pricing_events", "dispatch_events", "dispatch_pauses"], ["wallet_automation", "wallet_application_results", "pricing_changes", "pricing_events", "dispatch_events", "dispatch_pauses", "announcement_reads"]].map(older => [...temporary, ...older])]) {
    const legacy = { ...manifest(), tables: manifest().tables.filter(table => !removed.includes(table.name)) };
    assert.ok(backupManifest.safeParse(legacy).success);
    assert.ok(backupFile.safeParse({ archive: { ...archive(), ...legacy }, filename: `sub-pool-${id}.spbak` }).success);
  }
  for (const removed of [["usage_day_jobs"], ["temporary_events"], ["temporary_exits"], ["temporary_rounds"], ["temporary_events", "temporary_exits"], ["announcement_reads"], ["pricing_events"], ["dispatch_events", "dispatch_pauses"]]) assert.equal(backupManifest.safeParse({ ...manifest(), tables: manifest().tables.filter(table => !removed.includes(table.name)) }).success, false);
  assert.equal(backupManifest.safeParse({ ...manifest(), tables: manifest().tables.filter(table => table.name !== "notifications") }).success, false);
  assert.ok(backupFile.safeParse({ archive: archive(), filename: `sub-pool-${id}.spbak` }).success);
  for (const value of [{ ...manifest(), tables: manifest().tables.slice(1) }, { ...manifest(), rows: "2" }, { ...manifest(), excluded: [] }, { ...manifest(), format: "sqlite" }]) assert.equal(backupManifest.safeParse(value).success, false);
  for (const value of [{ archive: archive(), filename: "name-only.spbak" }, { archive: archive(), filename: `sub-pool-${id}.spbak`, content }]) assert.equal(backupFile.safeParse(value).success, false);
  assert.equal(backupArchive.safeParse({ ...archive(), secret_key: "must never cross this boundary" }).success, false);
  assert.equal(backupsOutputs.list.safeParse({ version: backupsVersion, key_available: true, archives: [archive(), archive()], next_after: null }).success, false);
  const streamed = { ...archive(), format: "sub-pool-pg-v2", scope: "full", bytes: "500000000",
    excluded: ["auth_sessions", "backup_archives", "backup_blob_chunks", "backup_blobs", "monitoring_worker", "restore_plans"] };
  assert.equal(streamed.tables.at(-1)?.name, "weekly_wallet_cycle_resolutions");
  assert.ok(backupFile.safeParse({ archive: streamed, filename: `sub-pool-${id}.spbak` }).success);
  assert.ok(backupsOutputs.export.safeParse(streamed).success);
  assert.equal(backupsOutputs.export.safeParse(archive()).success, false);
  assert.equal(backupsOutputs.export.safeParse({ ...streamed, scope: undefined }).success, false);
  const upgradeExcluded = ["auth_sessions", "background_work_claims", "backup_archives", "backup_blob_chunks", "backup_blobs", "monitoring_worker",
    "restore_plans", "upstream_request_budgets", "usage_fact_projections", "usage_projection_progress", "weekly_observation_checkpoints", "weekly_observation_projections"];
  assert.ok(backupArchive.safeParse({ ...streamed, excluded: upgradeExcluded }).success);
  assert.ok(backupArchive.safeParse({ ...streamed, excluded: [...upgradeExcluded, "weekly_wallet_recommendation_queue"] }).success);
  assert.ok(backupArchive.safeParse({
    ...streamed, excluded: [...upgradeExcluded, "weekly_wallet_recommendation_queue"],
    tables: streamed.tables.filter(table => !beforeCycleResolutions.includes(table.name)),
  }).success);
  assert.ok(backupArchive.safeParse({ ...streamed, excluded: upgradeExcluded, tables: streamed.tables.filter(table => !beforeRecommendations.includes(table.name)) }).success);
  assert.equal(backupArchive.safeParse({ ...streamed, excluded: upgradeExcluded.slice(0, -1) }).success, false);
  assert.ok(backupArchive.safeParse({ ...streamed, tables: streamed.tables.filter(table => !beforeIssuance.includes(table.name)) }).success);
  assert.equal(backupFile.safeParse({ archive: streamed, filename: `sub-pool-${id}.spbak`, content }).success, false);
  assert.equal(backupArchive.safeParse({ ...streamed, scope: "light" }).success, false);
});

test("restore receipts distinguish before-image, completion and manual review from connection verification", () => {
  assert.ok(restorePlan.safeParse(plan()).success);
  assert.ok(restorePlan.safeParse({ ...plan(), before_downloaded: true }).success);
  for (const value of [{ ...plan(), before_archive_id: null }, { ...plan(), state: "applied" }, { ...plan(), state: "blocked" }, { ...plan(), reviewed_at: "2026-11-08T01:02:00Z", reviewed_by: "administrator" }]) assert.equal(restorePlan.safeParse(value).success, false);
  const applied = { ...plan(), state: "applied", reason: "APPLIED", started_at: "2026-11-08T01:02:00Z", finished_at: "2026-11-08T01:02:01Z" };
  assert.ok(restorePlan.safeParse(applied).success);
  const checks = { plan_id: id, applied_at: applied.finished_at, source: manifest(), sessions: "prior_sessions_removed", active_api_keys: "0", monitoring_paused: true, mail_paused: true, connection_state: "verification_required", remote_effects: "not_replayed", reviewed_at: "2026-11-08T01:03:00Z", reviewed_by: "administrator" };
  assert.equal(restoreChecks.parse(checks).connection_state, "verification_required");
  assert.equal(restoreChecks.safeParse({ ...checks, connection_state: "assumed_verified" }).success, false);
  assert.equal(restoreChecks.safeParse({ ...checks, remote_effects: "replayed" }).success, false);
});

test("v3 receipts require the catalog after audit storage retirement", () => {
  const retired = new Set(["account_events", "pool_events", "pricing_events", "system_events", "usage_events", "wallet_automation"]);
  const previous = archive();
  const current = {
    ...previous, format: "sub-pool-pg-v3", scope: "full",
    tables: previous.tables.filter(table => !retired.has(table.name)),
    excluded: ["auth_sessions", "background_work_claims", "backup_archives", "backup_blob_chunks", "backup_blobs",
      "monitoring_worker", "restore_plans", "upstream_request_budgets", "usage_fact_projections", "usage_projection_progress",
      "weekly_observation_checkpoints", "weekly_observation_projections", "weekly_wallet_recommendation_queue"],
  };
  assert.equal(backupsOutputs.export.parse(current).tables.length, 53);
  const withManual = { ...current, tables: [...current.tables, { name: "manual_issuance_items", rows: "0" }] };
  assert.equal(backupsOutputs.export.parse(withManual).tables.length, 54);
  const withAllowances = { ...current, tables: [...withManual.tables, ...["allowance_reserves", "allowance_rounds", "allowance_operations"].map(name => ({ name, rows: "0" }))] };
  assert.equal(backupsOutputs.export.parse(withAllowances).tables.length, 57);
  const complete = { ...current, tables: [...withAllowances.tables, ...["wallet_debts","wallet_corrections"].map(name => ({ name, rows: "0" }))] };
  assert.equal(backupsOutputs.export.parse(complete).tables.length, 59);
  assert.equal(backupsOutputs.export.parse({...complete,tables:[...complete.tables,{name:"operation_incidents",rows:"0"}]}).tables.length,60);
  assert.equal(backupsOutputs.export.safeParse({ ...complete, tables: complete.tables.slice(0,-1) }).success, false);
  assert.equal(backupArchive.safeParse({ ...withAllowances, tables: withAllowances.tables.slice(0, -1) }).success, false);
  assert.equal(backupArchive.safeParse({ ...withManual, tables: withManual.tables.slice(1) }).success, false);
  assert.equal(backupArchive.safeParse({ ...current, tables: previous.tables }).success, false);
  assert.equal(backupArchive.safeParse({ ...current, excluded: current.excluded.slice(0, -1) }).success, false);
  assert.ok(backupArchive.safeParse({ ...current, format: "sub-pool-pg-v2", tables: previous.tables }).success);
  assert.equal(backupArchive.safeParse({ ...current, format: "sub-pool-pg-v2" }).success, false);
});

test("light restore receipts retain the clear counts issued before weekly cycle reviews", () => {
  const light = new Set([
    "auth_api_keys", "auth_users", "connection_config", "connection_sources", "estimate_config", "managed_accounts",
    "monitoring_config", "notification_config", "observation_management", "participant_bindings", "participants",
    "pool_contract_accounts", "pool_contract_participants", "pool_contracts", "pools", "security_config", "source_blocks",
    "system_settings", "upstream_write_grants", "wallet_automation",
  ]);
  const base = manifest();
  const receipt = { ...plan(), source_bytes: "500", source: {
    ...base, format: "sub-pool-pg-v2", scope: "light", tables: base.tables.filter(table => light.has(table.name)),
    excluded: ["auth_sessions", "backup_archives", "backup_blob_chunks", "backup_blobs", "monitoring_worker", "restore_plans"],
  }, cleared_tables: base.tables.filter(table => !light.has(table.name)) };
  assert.ok(restorePlan.safeParse(receipt).success);
  assert.ok(restorePlan.safeParse({
    ...receipt, cleared_tables: receipt.cleared_tables.filter(table => table.name !== "weekly_wallet_cycle_resolutions"),
  }).success);
  assert.equal(restorePlan.safeParse({
    ...receipt, cleared_tables: receipt.cleared_tables.filter(table => table.name !== "notifications"),
  }).success, false);
  const currentCleared = receipt.cleared_tables.filter(table =>
    !["account_events", "pool_events", "pricing_events", "system_events", "usage_events"].includes(table.name));
  assert.ok(restorePlan.safeParse({ ...receipt, cleared_tables: currentCleared }).success);
  const current = {
    ...receipt, source: { ...receipt.source, format: "sub-pool-pg-v3",
      tables: receipt.source.tables.filter(table => table.name !== "wallet_automation"),
      excluded: ["auth_sessions", "background_work_claims", "backup_archives", "backup_blob_chunks", "backup_blobs",
        "monitoring_worker", "restore_plans", "upstream_request_budgets", "usage_fact_projections", "usage_projection_progress",
        "weekly_observation_checkpoints", "weekly_observation_projections", "weekly_wallet_recommendation_queue"],
    },
    cleared_tables: currentCleared,
  };
  assert.ok(restorePlan.safeParse(current).success);
  assert.equal(restorePlan.safeParse({ ...current, cleared_tables: receipt.cleared_tables }).success, false);
});

test("backup commands reject inline or filename-only uploads and missing acknowledgement before dispatch", async () => {
  let calls = 0;
  const client = createBackupsClient("http://127.0.0.1:4200", async () => { calls++; throw new Error("must not dispatch invalid input"); });
  await assert.rejects(client.preflight({ request_id: id, filename: "example.spbak" } as never));
  await assert.rejects(client.apply({ id, target_basis: "a".repeat(64), acknowledged: false } as never));
  await assert.rejects(client.preflight({ request_id: id, content: "SUB-POOL-PG-BACKUP/1\nAAAA\n" } as never));
  await assert.rejects(client.export({ request_id: id, include_secrets: false } as never));
  assert.equal(calls, 0);
});

test("large protected files validate without recursive regular-expression limits", () => {
  const large = "SUB-POOL-PG-BACKUP/1\n" + "A".repeat(8 * 1024 * 1024) + "\n";
  assert.ok(legacyBackupContent.safeParse(large).success);
});

test("lost backup replies keep caller-known operation IDs and do not retry writes", async () => {
  let exports = 0, reads = 0;
  const client = createBackupsClient("http://127.0.0.1:4200", async (input, init) => {
    const request = new Request(input, init);
    if (new URL(request.url).pathname.endsWith("/export")) { exports++; assert.deepEqual(await request.json(), { request_id: id, include_secrets: false, scope: "full" }); throw new TypeError("owned lost export response"); }
    reads++; assert.deepEqual(await request.json(), { id });
    return Response.json({ archive: archive(), filename: `sub-pool-${id}.spbak` });
  });
  await assert.rejects(client.export({ request_id: id, include_secrets: false, scope: "full" }));
  const file = await client.get({ id }); assert.deepEqual(file, { archive: archive(), filename: `sub-pool-${id}.spbak` });
  assert.equal(exports, 1); assert.equal(reads, 1);
});
