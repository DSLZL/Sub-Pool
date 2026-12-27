import { oc } from "@orpc/contract";
import { z } from "zod";
import { authErrorData, timestamp } from "./auth";
import { usageNanos } from "./usage";
import { objectID, revision } from "./users";

export const connectionVersion = "connection-v2";
const baseURL = z.string().min(1).max(2048).url();
const credential = z.string().max(8192);
const positiveID = z.string().regex(/^[1-9]\d{0,18}$/).refine(value => BigInt(value) <= 9223372036854775807n);
const capabilityID = z.enum([
  "health", "version.read", "accounts.read", "usage.read", "wallet.read", "pricing.read", "run_mode",
  "management_auth", "quota.read", "wallet.write", "scheduling.write", "pricing.write",
]);
export const capabilityCheck = z.strictObject({
  id: capabilityID,
  state: z.enum(["available", "denied", "unsupported", "unverified", "failed"]),
  reason: z.enum([
    "NOT_CONFIGURED", "VERIFIED_READ", "INVALID_RESPONSE", "NETWORK_ERROR", "TIMEOUT", "REDIRECT_REFUSED",
    "UPSTREAM_ERROR", "UNAUTHORIZED", "FORBIDDEN", "COMPLIANCE_REQUIRED", "ROUTE_UNAVAILABLE", "RATE_LIMITED",
    "UPSTREAM_BUDGET_UNAVAILABLE", "UPSTREAM_BUDGET_CONFIGURATION",
    "MODE_REQUIRES_JWT", "VERSION_UNVERIFIED", "MODE_PROBE_EMPTY", "MODE_PROBE_REQUIRED",
    "NO_VISIBLE_RESOURCE", "NO_VERIFIED_ADMIN_READ", "ACCOUNT_CHECK_REQUIRED", "WRITE_NOT_PROBED", "PRICING_CHECK_REQUIRED",
    "PRICING_FIELDS_UNREPORTED", "VERIFIED_PASSIVE_QUOTA", "QUOTA_IDENTITY_UNVERIFIED", "QUOTA_WINDOW_UNVERIFIED", "QUOTA_SNAPSHOT_STALE",
    "ATOMIC_BALANCE_REQUIRED", "STANDARD_MODE_REQUIRED", "CONTROL_BINDING_REQUIRED", "WRITE_EVIDENCE_REQUIRED", "VERIFIED_WRITE",
  ]),
  http_status: z.number().int().min(100).max(599).nullable(),
  latency_ms: z.number().int().nonnegative().max(Number.MAX_SAFE_INTEGER).nullable(),
  evidence: z.strictObject({ upstream_id: positiveID, verified_at: timestamp, account_revision: revision.optional() }).optional(),
}).refine(({ id, state, reason, evidence, http_status, latency_ms }) => {
  if (reason === "VERSION_UNVERIFIED") return id === "version.read" && state === "available" && evidence === undefined;
  if (reason === "MODE_PROBE_EMPTY") return id === "run_mode" && state === "failed" && http_status === 200 && evidence === undefined;
  if (reason === "MODE_PROBE_REQUIRED") return id === "run_mode" && state === "unverified" && evidence === undefined;
  const controlledWrite = id === "wallet.write" || id === "scheduling.write" || id === "pricing.write";
  if (reason === "UPSTREAM_BUDGET_UNAVAILABLE" || reason === "UPSTREAM_BUDGET_CONFIGURATION") {
    return !controlledWrite && state === "failed" && http_status === null && latency_ms === null && evidence === undefined;
  }
  if (reason === "VERIFIED_WRITE") return controlledWrite && state === "available" && !!evidence
    && evidence.account_revision === undefined && http_status === null && latency_ms === null;
  if (reason === "VERIFIED_PASSIVE_QUOTA") return id === "quota.read" && state === "available" && !!evidence?.account_revision;
  if (evidence) return id === "pricing.read" && state === "available" && reason === "VERIFIED_READ" && evidence.account_revision === undefined;
  if (reason === "ATOMIC_BALANCE_REQUIRED") return id === "wallet.write" && state === "unverified";
  if (controlledWrite) return state === "unverified" && [
    "WRITE_NOT_PROBED", "MODE_REQUIRES_JWT", "STANDARD_MODE_REQUIRED", "CONTROL_BINDING_REQUIRED", "WRITE_EVIDENCE_REQUIRED",
  ].includes(reason);
  return true;
});
export const diagnostic = z.strictObject({
  checked_at: timestamp, revision, source_id: objectID.nullable(), saved: z.boolean(),
  version: z.string().min(1).max(128).nullable(), version_since: timestamp.optional(), run_mode: z.enum(["standard", "simple"]).nullable(),
  usage_page_size: z.literal([100, 500, 1000]).optional(),
  checks: z.array(capabilityCheck).length(12).refine(checks => new Set(checks.map(check => check.id)).size === 12),
}).refine(value => (value.version !== null) === (value.checks.find(check => check.id === "version.read")?.state === "available")
  && (value.run_mode !== null) === (value.checks.find(check => check.id === "run_mode")?.state === "available")
  && (!value.saved || value.source_id !== null)
  && (!value.version_since || value.version !== null)
  && (value.usage_page_size === undefined || value.version === "0.2.23"
    && value.checks.some(check => check.id === "usage.read" && (check.state === "available" || check.reason === "NO_VISIBLE_RESOURCE")))
  && value.checks.every(check => {
    if (check.reason === "VERIFIED_WRITE") {
      const since = usageNanos(value.version_since ?? value.checked_at);
      const verifiedAt = check.evidence ? usageNanos(check.evidence.verified_at) : null;
      return value.saved && value.run_mode === "standard" && since !== null && verifiedAt !== null && verifiedAt >= since;
    }
    if (check.id === "quota.read" && check.state === "available") return value.saved && check.reason === "VERIFIED_PASSIVE_QUOTA";
    if (check.id === "pricing.read" && check.state === "available") return check.evidence !== undefined;
    return true;
  }));
export const configuration = z.strictObject({
  revision, source_id: objectID.nullable(), base_url: z.union([z.literal(""), baseURL]),
  credential_set: z.boolean(), credential_kind: z.enum(["api_key", "bearer"]).nullable(),
  secret_storage_available: z.boolean(), saved_at: timestamp.nullable(), diagnostic: diagnostic.nullable(),
}).refine(value => (value.source_id === null) === (value.base_url === "")
  && value.credential_set === (value.credential_kind !== null)
  && (!value.credential_set || value.source_id !== null)
  && (!value.diagnostic || value.diagnostic.saved && value.diagnostic.revision === value.revision && value.diagnostic.source_id === value.source_id));
export const settings = z.strictObject({ revision, timezone: z.string().min(1).max(64), saved_at: timestamp.nullable() });
const count = z.string().regex(/^(0|[1-9]\d{0,18})$/).pipe(z.string().refine(value => BigInt(value) <= 9223372036854775807n));
export const connectionImpact = z.strictObject({
  revision, source_id: objectID.nullable(), checked_at: timestamp,
  managed_accounts: count, participant_bindings: count, dispatch_open: count, pricing_open: count,
  wallet_rejected: count, wallet_unconfirmed: count,
}).refine(value => value.source_id !== null || [value.managed_accounts, value.participant_bindings,
  value.dispatch_open, value.pricing_open, value.wallet_rejected, value.wallet_unconfirmed].every(count => count === "0"));
export const discoveredAccount = z.strictObject({
  upstream_id: positiveID, name: z.string().min(1).max(512), platform: z.string().min(1).max(64),
  type: z.string().min(1).max(64), status: z.string().min(1).max(64), schedulable: z.boolean(),
  eligibility: z.enum(["unsupported", "unverified"]),
  reason: z.enum(["NOT_OPENAI_OAUTH", "RESOURCE_IDENTITY_UNVERIFIED"]),
});
export const discovery = z.strictObject({
  revision, source_id: objectID, page: z.number().int().min(1).max(2147483647),
  total: z.string().regex(/^(0|[1-9]\d*)$/).refine(value => BigInt(value) <= 214748364700n).nullable(),
  next_page: z.number().int().min(2).max(2147483647).nullable(),
  accounts: z.array(discoveredAccount).max(100).refine(accounts => new Set(accounts.map(account => account.upstream_id)).size === accounts.length),
  read: capabilityCheck,
}).refine(value => value.read.id === "accounts.read"
  && (value.read.state === "available"
    ? value.total !== null && (value.next_page === null || value.next_page === value.page + 1)
    : value.total === null && value.next_page === null && value.accounts.length === 0));
const writeCapability = z.enum(["pricing", "scheduling", "wallet"]);
const confirmationSHA256 = z.string().regex(/^[0-9a-f]{64}$/);
const writeGrant = z.strictObject({
  id: revision, granted_by: objectID, granted_at: timestamp, confirmation_sha256: confirmationSHA256,
  revoked_by: objectID.nullable(), revoked_at: timestamp.nullable(),
}).refine(value => (value.revoked_by === null) === (value.revoked_at === null));
export const walletWriteBlockReason = z.enum([
  "MONITORING_DISABLED", "CONNECTION_NOT_CONFIGURED", "CONNECTION_REVERIFICATION_REQUIRED",
  "PARTICIPANT_OR_POOL_UNAVAILABLE", "ISSUANCE_IN_PROGRESS", "PENDING_ADJUSTMENT", "ISSUANCE_PLAN_UNAVAILABLE",
  "SOURCE_WRITE_GRANT_REQUIRED", "UPSTREAM_WRITES_DISABLED", "BASIS_CHANGED", "WALLET_FIELDS_UNVERIFIED",
  "WRITE_MODE_UNVERIFIED", "WRITE_MODE_SIMPLE", "MODE_PROBE_EMPTY",
  "SETTINGS_UNREADABLE", "AFFILIATE_SETTINGS_UNVERIFIED", "AFFILIATE_REBATE_ACTIVE", "UPSTREAM_BUSY",
  "WRITE_PREFLIGHT_REQUIRED", "WRITE_PREFLIGHT_STALE", "SECRET_STORAGE_UNAVAILABLE",
]);
export type WalletWriteBlockReason = z.infer<typeof walletWriteBlockReason>;

const writeGrants = z.strictObject({
  source_id: objectID.nullable(), connection_revision: revision, upstream_writes_disabled: z.boolean(),
  confirmation_text: z.string().min(1).max(1024), confirmation_sha256: confirmationSHA256,
  grants: z.array(z.strictObject({ capability: writeCapability, grant: writeGrant.nullable() })).length(3),
  wallet_preflight: z.strictObject({ checked_at: timestamp.nullable(), blocked_reason: walletWriteBlockReason.nullable() })
    .refine(value => value.checked_at !== null || value.blocked_reason !== null).optional(),
}).refine(value => new Set(value.grants.map(status => status.capability)).size === 3 &&
  (value.source_id !== null || value.grants.every(status => status.grant === null)));
export const writeGrantUpdate = z.strictObject({
  source_id: objectID, connection_revision: revision, capability: writeCapability,
  expected_grant_id: z.union([z.literal("0"), revision]), enabled: z.boolean(), confirmation_sha256: confirmationSHA256,
  current_password: z.string().min(1).max(128).refine(value => new TextEncoder().encode(value).length <= 128),
});
export const connectionOutputs = {
  get: configuration, impact: connectionImpact, save: z.strictObject({ configuration, source_changed: z.boolean() }),
  test: diagnostic, discover: discovery, settings, updateSettings: settings, writeGrants,
};
const base = oc.errors({
  BAD_REQUEST: { status: 400, data: authErrorData },
  UNAUTHORIZED: { status: 401, data: authErrorData },
  FORBIDDEN: { status: 403, data: authErrorData },
  SOURCE_BLOCKED: { status: 403, data: authErrorData },
  NOT_FOUND: { status: 404, data: authErrorData },
  CONFLICT: { status: 409, data: authErrorData },
  CONNECTION_NOT_CONFIGURED: { status: 409, data: authErrorData },
  CONNECTION_REVERIFICATION_REQUIRED: { status: 409, data: authErrorData },
  TOO_MANY_REQUESTS: { status: 429, data: authErrorData },
  INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
  SECRET_STORAGE_UNAVAILABLE: { status: 503, data: authErrorData },
});
export const connectionContract = {
  get: base.route({ method: "GET", path: "/api/v1/connection" }).input(z.strictObject({})).output(configuration),
  impact: base.route({ method: "GET", path: "/api/v1/connection/impact" }).input(z.strictObject({})).output(connectionImpact),
  writeGrants: base.route({ method: "GET", path: "/api/v1/connection/write-grants" }).input(z.strictObject({})).output(writeGrants),
  updateWriteGrant: base.errors({ CURRENT_PASSWORD_INVALID: { status: 403, data: authErrorData } })
    .route({ method: "POST", path: "/api/v1/connection/write-grants/update" }).input(writeGrantUpdate).output(writeGrants),
  save: base.route({ method: "POST", path: "/api/v1/connection/save" })
    .input(z.strictObject({ revision, base_url: baseURL, credential_action: z.enum(["keep", "replace", "clear"]),
      credential, confirmation: z.union([z.literal(""), z.literal("更换地址")]) })
      .refine(value => value.credential_action === "replace" ? value.credential.length > 0 : value.credential === ""))
    .output(connectionOutputs.save),
  test: base.route({ method: "POST", path: "/api/v1/connection/test" })
    .input(z.strictObject({ revision, base_url: baseURL, credential })).output(diagnostic),
  discover: base.route({ method: "POST", path: "/api/v1/connection/discover" })
    .input(z.strictObject({ revision, source_id: objectID, page: z.number().int().min(1).max(2147483647), search: z.string().max(256) }))
    .output(discovery),
  settings: base.route({ method: "GET", path: "/api/v1/settings" }).input(z.strictObject({})).output(settings),
  updateSettings: base.route({ method: "POST", path: "/api/v1/settings/update" })
    .input(z.strictObject({ revision, timezone: z.string().min(1).max(64) })).output(settings),
};

export type ConnectionConfiguration = z.infer<typeof configuration>;
export type ConnectionImpact = z.infer<typeof connectionImpact>;
export type ConnectionWriteGrants = z.infer<typeof writeGrants>;
export type ConnectionWriteCapability = z.infer<typeof writeCapability>;
export type ConnectionDiagnostic = z.infer<typeof diagnostic>;
export type CapabilityCheck = z.infer<typeof capabilityCheck>;
export type DiscoveredAccount = z.infer<typeof discoveredAccount>;
export type Discovery = z.infer<typeof discovery>;
export type SystemSettings = z.infer<typeof settings>;
