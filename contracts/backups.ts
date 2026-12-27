import { oc } from "@orpc/contract";
import { z } from "zod";
import { authErrorData, timestamp as utc } from "./auth";
import { objectID, revision, count } from "./users";

export const backupsVersion = "backup-v2";
export const backupFileFormat = "sub-pool-pg-v1";
export const backupStreamV2Format = "sub-pool-pg-v2";
export const backupStreamFormat = "sub-pool-pg-v3";
export const backupMaxFileBytes = 12 * 1024 * 1024;
export const backupTables = [
  "account_events", "announcement_reads", "auth_api_keys", "auth_events", "auth_login_limits", "auth_users", "collection_jobs", "collection_runs",
  "connection_config", "connection_sources", "dispatch_events", "dispatch_pauses", "estimate_config", "estimate_results", "maintenance_plans", "managed_accounts", "management_events",
  "monitoring_config", "native_wallet_financial_samples", "native_weekly_estimates", "notification_config", "notifications", "observation_changes", "observation_management", "participant_bindings", "participant_events",
  "participants", "pool_contract_accounts", "pool_contract_participants", "pool_contracts", "pool_events", "pools", "pricing_changes", "pricing_events", "quota_observations", "security_config",
  "source_blocks", "system_events", "system_settings", "temporary_events", "temporary_exits", "temporary_rounds", "upstream_write_grants",
  "usage_attributions", "usage_capture_facts", "usage_captures", "usage_day_jobs", "usage_events",
  "wallet_application_requests", "wallet_application_results", "wallet_automation", "wallet_reads", "wallet_recommendations", "weekly_wallet_allocations", "weekly_wallet_groups",
  "weekly_wallet_issuance_phases", "weekly_wallet_issuances", "weekly_wallet_recommendations", "weekly_wallet_cycle_resolutions",
] as const;
const retiredTables = new Set(["account_events", "pool_events", "pricing_events", "system_events", "usage_events", "wallet_automation"]);
const beforeManualIssuance = backupTables.filter(name => !retiredTables.has(name));
const beforeAllowances = [...beforeManualIssuance, "manual_issuance_items"] as const;
const allowanceTables = ["allowance_reserves", "allowance_rounds", "allowance_operations"] as const;
const beforeReconciliation = [...beforeAllowances, ...allowanceTables] as const;
const reconciliationTables = ["wallet_debts", "wallet_corrections"] as const;
const beforeOperations = [...beforeReconciliation, ...reconciliationTables] as const;
const currentTables = [...beforeOperations,"operation_incidents"] as const;
const lightTableNames = new Set([
  "auth_users", "auth_api_keys", "connection_config", "connection_sources", "estimate_config", "managed_accounts",
  "monitoring_config", "notification_config", "observation_management", "participant_bindings", "participants",
  "pool_contract_accounts", "pool_contract_participants", "pool_contracts", "pools", "security_config", "source_blocks",
  "system_settings", "upstream_write_grants", "wallet_automation",
]);
const lightTables = backupTables.filter(name => lightTableNames.has(name));
const currentLightTables = currentTables.filter(name => lightTableNames.has(name));
const scope = z.enum(["full", "light"]);
export type BackupScope = z.infer<typeof scope>;
// Keep protected files/receipts readable after an upgrade; Go alone decides restore compatibility.
const beforeWeeklyCycleResolutions = backupTables.filter(name => name !== "weekly_wallet_cycle_resolutions");
const beforeWeeklyRecommendations = beforeWeeklyCycleResolutions.filter(name => name !== "weekly_wallet_recommendations");
const beforeWeeklyIssuance = beforeWeeklyRecommendations.filter(name => name !== "weekly_wallet_issuances" && name !== "weekly_wallet_issuance_phases");
const beforeNativeFinancial = beforeWeeklyIssuance.filter(name => name !== "native_wallet_financial_samples");
const beforeWeeklyWalletGroups = beforeNativeFinancial.filter(name => name !== "weekly_wallet_groups");
const beforeWriteGrants = beforeWeeklyWalletGroups.filter(name => name !== "upstream_write_grants");
const beforeUsageDays = beforeWriteGrants.filter(name => name !== "usage_day_jobs");
const beforeWeeklyWallet = beforeUsageDays.filter(name => name !== "weekly_wallet_allocations");
const beforeNativeWeekly = beforeWeeklyWallet.filter(name => name !== "native_weekly_estimates");
const beforeTemporary = beforeNativeWeekly.filter(name => name !== "temporary_events" && name !== "temporary_exits" && name !== "temporary_rounds");
const beforeWalletAutomation = beforeTemporary.filter(name => name !== "wallet_automation");
const beforeWalletResults = beforeWalletAutomation.filter(name => name !== "wallet_application_results");
const beforePricing = beforeWalletResults.filter(name => name !== "pricing_changes" && name !== "pricing_events");
const beforeDispatch = beforePricing.filter(name => name !== "dispatch_events" && name !== "dispatch_pauses");
const legacyTables = [beforeNativeFinancial, beforeWeeklyWalletGroups, beforeWriteGrants, beforeUsageDays, beforeWeeklyWallet, beforeNativeWeekly, beforeTemporary, beforeWalletAutomation, beforeWalletResults, beforePricing, beforeDispatch, beforeDispatch.filter(name => name !== "announcement_reads")];
const fullTableSets = [backupTables, beforeWeeklyCycleResolutions, beforeWeeklyRecommendations, beforeWeeklyIssuance];
const currentClearedTables = currentTables.filter(name => !lightTableNames.has(name));
const v2ClearedTableSets = [backupTables, beforeWeeklyCycleResolutions].map(tables => tables.filter(name => !lightTableNames.has(name)));
const timestamp = utc.regex(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/);
const fingerprint = z.string().regex(/^[a-f0-9]{64}$/);
const exclusions = z.tuple([z.literal("auth_sessions"), z.literal("backup_archives"), z.literal("monitoring_worker"), z.literal("restore_plans")]);
const streamExclusions = z.tuple([z.literal("auth_sessions"), z.literal("backup_archives"), z.literal("backup_blob_chunks"), z.literal("backup_blobs"), z.literal("monitoring_worker"), z.literal("restore_plans")]);
const workerExclusionItems = [z.literal("auth_sessions"), z.literal("background_work_claims"), z.literal("backup_archives"), z.literal("backup_blob_chunks"), z.literal("backup_blobs"), z.literal("monitoring_worker"), z.literal("restore_plans"), z.literal("upstream_request_budgets")] as const;
const workerExclusions = z.tuple(workerExclusionItems);
const projectionExclusionItems = [...workerExclusionItems, z.literal("usage_fact_projections"), z.literal("usage_projection_progress"), z.literal("weekly_observation_checkpoints"), z.literal("weekly_observation_projections")] as const;
const projectionExclusions = z.tuple(projectionExclusionItems);
const scheduledWalletExclusions = z.tuple([...projectionExclusionItems, z.literal("weekly_wallet_recommendation_queue")]);
const tableCount = z.strictObject({ name: z.enum([...backupTables, "manual_issuance_items", ...allowanceTables, ...reconciliationTables,"operation_incidents"]), rows: count });
const matchingTables = (values: { name: string }[], names: readonly string[]) => values.length === names.length && values.every((table, i) => table.name === names[i]);
export const backupManifest = z.strictObject({
  format: z.enum([backupFileFormat, backupStreamV2Format, backupStreamFormat]), scope: scope.optional(),
  source_cutoff: timestamp, include_secrets: z.boolean(), schema_fingerprint: fingerprint,
  rows: count, tables: z.array(tableCount).max(currentTables.length), excluded: z.union([exclusions, streamExclusions, workerExclusions, projectionExclusions, scheduledWalletExclusions]),
}).refine(v => {
  if (v.tables.reduce((sum, table) => sum + BigInt(table.rows), 0n) !== BigInt(v.rows)) return false;
  if (v.format === backupStreamFormat) {
    return v.excluded.at(-1) === "weekly_wallet_recommendation_queue" && v.scope !== undefined
      && (v.scope === "light" ? matchingTables(v.tables, currentLightTables)
      : matchingTables(v.tables, currentTables) || matchingTables(v.tables, beforeOperations) || matchingTables(v.tables, beforeReconciliation) || matchingTables(v.tables, beforeAllowances) || matchingTables(v.tables, beforeManualIssuance));
  }
  if (v.format === backupStreamV2Format) {
    return v.excluded.length !== 4 && v.scope !== undefined && (v.scope === "light" ? matchingTables(v.tables, lightTables)
      : fullTableSets.some(tables => matchingTables(v.tables, tables)));
  }
  return v.scope !== "light" && BigInt(v.rows) <= 250000n && v.tables.every(table => BigInt(table.rows) <= 100000n)
    && [...fullTableSets, ...legacyTables].some(tables => matchingTables(v.tables, tables));
});
export const backupArchive = backupManifest.safeExtend({
  id: objectID, kind: z.enum(["export", "pre_restore"]), created_at: timestamp, actor_username: z.string().min(1).max(256),
  file_sha256: fingerprint, bytes: revision,
}).refine(v => (v.format !== backupFileFormat || BigInt(v.bytes) <= BigInt(backupMaxFileBytes))
  && (v.kind !== "pre_restore" || v.scope !== "light" && v.include_secrets));
export const legacyBackupContent = z.string().min(1).max(backupMaxFileBytes).regex(/^SUB-POOL-PG-BACKUP\/1\n[A-Za-z0-9+/]+={0,2}\n$/)
  .refine(v => (v.length - "SUB-POOL-PG-BACKUP/1\n".length - 1) % 4 === 0);
export const backupFile = z.strictObject({ archive: backupArchive, filename: z.string() })
  .refine(v => v.filename === `sub-pool-${v.archive.id}.spbak`);
const blocker = z.enum(["COLLECTION_ACTIVE", "MAIL_ACTIVE", "MAINTENANCE_ACTIVE", "REMOTE_WRITE_UNCONFIRMED", "BACKUP_COLLECTION_ACTIVE", "BACKUP_MAIL_ACTIVE", "BACKUP_MAINTENANCE_ACTIVE", "BACKUP_REMOTE_WRITE_UNCONFIRMED", "BACKUP_SOURCE_BLOCKED", "WEEKLY_WALLET_HISTORY_CHANGED"]);
export const restorePlan = z.strictObject({
  id: objectID, created_at: timestamp, expires_at: timestamp,
  state: z.enum(["ready", "blocked", "applying", "applied", "expired", "failed"]),
  reason: z.enum(["READY", "RESTORE_BLOCKED", "APPLYING", "APPLIED", "PLAN_EXPIRED", "BASIS_CHANGED", "BUSY_STATE_CHANGED", "WORKER_INTERRUPTED", "RESTORE_FAILED", "AUTHORIZATION_EXPIRED", "TARGET_REPLACED"]),
  file_sha256: fingerprint, target_basis: fingerprint, before_archive_id: objectID.nullable(), blockers: z.array(blocker).max(blocker.options.length),
  source_bytes: revision.optional(), cleared_tables: z.array(tableCount).max(backupTables.length).optional(), before_downloaded: z.boolean().optional(),
  started_at: timestamp.nullable(), finished_at: timestamp.nullable(), reviewed_at: timestamp.nullable(), reviewed_by: z.string().min(1).max(256).nullable(), source: backupManifest,
}).refine(v =>
  Date.parse(v.expires_at) > Date.parse(v.created_at)
  && (!["ready", "applying", "applied"].includes(v.state) || v.before_archive_id !== null)
  && (["applied", "expired", "failed"].includes(v.state) === (v.finished_at !== null))
  && (!["applying", "applied"].includes(v.state) || v.started_at !== null)
  && ((v.reviewed_at === null) === (v.reviewed_by === null))
  && (v.reviewed_at === null || v.state === "applied")
  && (v.state !== "blocked" || v.blockers.length > 0)
  && (v.source.format === backupFileFormat || v.source_bytes !== undefined)
  && (v.source.scope === "light" ? matchingTables(v.cleared_tables ?? [], currentClearedTables)
      || matchingTables(v.cleared_tables ?? [], beforeOperations.filter(name => !lightTableNames.has(name)))
    || matchingTables(v.cleared_tables ?? [], beforeReconciliation.filter(name => !lightTableNames.has(name)))
    || matchingTables(v.cleared_tables ?? [], beforeAllowances.filter(name => !lightTableNames.has(name)))
    || matchingTables(v.cleared_tables ?? [], beforeManualIssuance.filter(name => !lightTableNames.has(name)))
    || v.source.format === backupStreamV2Format && v2ClearedTableSets.some(tables => matchingTables(v.cleared_tables ?? [], tables))
    : !v.cleared_tables?.length)
  && (!v.before_downloaded || v.state === "ready" && !!v.before_archive_id));
export const restoreChecks = z.strictObject({
  plan_id: objectID, applied_at: timestamp, source: backupManifest, sessions: z.literal("prior_sessions_removed"), active_api_keys: count,
  monitoring_paused: z.boolean(), mail_paused: z.boolean(), connection_state: z.enum(["not_configured", "verification_required", "verified_after_restore"]),
  remote_effects: z.literal("not_replayed"), reviewed_at: timestamp.nullable(), reviewed_by: z.string().min(1).max(256).nullable(),
}).refine(v => (v.reviewed_at === null) === (v.reviewed_by === null));
export const backupsOutputs = {
  list: z.strictObject({ version: z.enum([backupsVersion, "backup-v1"]), key_available: z.boolean(), archives: z.array(backupArchive).max(100), next_after: objectID.nullable() })
    .refine(v => new Set(v.archives.map(a => a.id)).size === v.archives.length && (v.next_after === null || v.archives.at(-1)?.id === v.next_after)),
  export: backupArchive.refine(v => v.format !== backupFileFormat && v.kind === "export"),
  get: backupFile, preflight: restorePlan, plan: restorePlan, apply: restorePlan, checks: restoreChecks, review: restorePlan,
};
const base = oc.errors({
  BACKUP_INVALID: { status: 400, data: authErrorData }, BACKUP_SCHEMA_INCOMPATIBLE: { status: 409, data: authErrorData },
  BACKUP_LIMIT_EXCEEDED: { status: 413, data: authErrorData }, RESTORE_BUSY: { status: 409, data: authErrorData },
  SECRET_STORAGE_UNAVAILABLE: { status: 503, data: authErrorData },
  BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData }, FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData },
  NOT_FOUND: { status: 404, data: authErrorData }, CONFLICT: { status: 409, data: authErrorData }, PAYLOAD_TOO_LARGE: { status: 413, data: authErrorData },
  TOO_MANY_REQUESTS: { status: 429, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData }, SERVICE_UNAVAILABLE: { status: 503, data: authErrorData },
});
const knownID = z.strictObject({ id: objectID });
export const backupsContract = {
  export: base.route({ method: "POST", path: "/api/v1/backups/export" }).input(z.strictObject({ request_id: objectID, include_secrets: z.boolean(), scope })).output(backupsOutputs.export),
  get: base.route({ method: "POST", path: "/api/v1/backups/get" }).input(knownID).output(backupFile),
  list: base.route({ method: "POST", path: "/api/v1/backups/list" }).input(z.strictObject({ after: z.union([z.literal(""), objectID]), limit: z.number().int().min(1).max(100) })).output(backupsOutputs.list),
  preflight: base.route({ method: "POST", path: "/api/v1/backups/preflight" }).input(z.strictObject({ request_id: objectID, archive_id: objectID })).output(restorePlan),
  plan: base.route({ method: "POST", path: "/api/v1/backups/plan" }).input(knownID).output(restorePlan),
  apply: base.route({ method: "POST", path: "/api/v1/backups/apply" }).input(z.strictObject({ id: objectID, target_basis: fingerprint, acknowledged: z.literal(true) })).output(restorePlan),
  checks: base.route({ method: "POST", path: "/api/v1/backups/checks" }).input(knownID).output(restoreChecks),
  review: base.route({ method: "POST", path: "/api/v1/backups/review" }).input(z.strictObject({ id: objectID, acknowledged: z.literal(true) })).output(restorePlan),
};
export type BackupArchive = z.infer<typeof backupArchive>;
export type BackupFile = z.infer<typeof backupFile>;
export type RestorePlan = z.infer<typeof restorePlan>;
export type RestoreChecks = z.infer<typeof restoreChecks>;
