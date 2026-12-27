import { oc } from "@orpc/contract";
import { z } from "zod";
import { authErrorData, timestamp } from "./auth";
import { objectID, revision, count } from "./users";
import { usageNanos } from "./usage";

export const notificationsVersion = "notifications-v3";
export const operationKind = z.enum(["missed","stale","usage","wallet","expired","temporary","cycle","background"]);
const alerts = z.array(z.strictObject({ kind: operationKind, site:z.boolean(), mail:z.boolean(), recovery:z.boolean(), dedupe_seconds:z.int().min(60).max(86400) }))
  .length(operationKind.options.length).refine(rows => new Set(rows.map(r => r.kind)).size === rows.length);
export type OperationAlerts = z.infer<typeof alerts>;
const emptyOrID = z.union([z.literal(""), objectID]);
const emptyOrTime = z.union([z.literal(""), timestamp]);
const address = z.string().max(254).regex(/^[A-Za-z0-9.!#$%&'*+/=?^_`{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$/).refine(v => !v.includes(".."));
const emptyOrAddress = z.union([z.literal(""), address]);
const smtp = z.strictObject({ host: z.string().max(253), port: z.number().int().min(1).max(65535), tls: z.enum(["tls", "starttls", "loopback_plain"]), username: z.string().max(256).refine(v => !/[\r\n\0]/.test(v)) });
const preferences = z.strictObject({ balance_low: z.boolean(), recommendation_changed: z.boolean(), estimate_changed: z.boolean(), collection_failed: z.boolean() });
const fields = { revision, enabled: z.boolean(), financial_enabled: z.boolean(), channel: z.enum(["smtp", "resend"]), from: emptyOrAddress, recipient: emptyOrAddress, smtp, preferences, dedupe_seconds: z.number().int().min(60).max(86400) };
const financialCapability = <K extends string>(kind: K) => z.strictObject({ kind: z.literal(kind), available: z.boolean(), effective: z.boolean(), reason: z.enum(["FINANCIAL_BASIS_UNAVAILABLE", "SIMULATED_COMPLETE_BASIS_ONLY", "NATIVE_CONFIRMED_BASIS_ONLY"]) })
  .refine(v => v.available === (v.reason !== "FINANCIAL_BASIS_UNAVAILABLE") && (v.available || !v.effective));
export const notificationConfiguration = z.strictObject({
  alerts:alerts.optional(), alerts_active:z.boolean().optional(),
  ...fields, native_source_id: objectID.nullable(), native_financial_enabled: z.boolean(), secret_set: z.boolean(), secret_storage_available: z.boolean(), saved_at: timestamp.nullable(),
  capabilities: z.tuple([financialCapability("balance_low"), financialCapability("recommendation_changed"), financialCapability("estimate_changed"), z.strictObject({ kind: z.literal("collection_failed"), available: z.literal(true), effective: z.boolean(), reason: z.literal("CONFIRMED_COLLECTION_FAILURES_ONLY") })]),
}).refine(v => (!v.native_financial_enabled || v.financial_enabled && v.native_source_id !== null)
  && v.capabilities.slice(0, 3).every(item => item.reason === v.capabilities[0].reason
    && (item.reason === "NATIVE_CONFIRMED_BASIS_ONLY") === (v.native_source_id !== null))
  && v.capabilities.every(item => !item.effective || v.enabled && v.preferences[item.kind] && !!v.from && !!v.recipient
    && (!v.secret_set || v.secret_storage_available) && (item.kind === "collection_failed" || (v.native_source_id === null ? v.financial_enabled : v.native_financial_enabled))));
export const notificationSaveInput = z.strictObject({ ...fields, alerts:alerts.optional(), activate_alerts_source_id:objectID.optional(), activate_native_source_id: objectID.optional(), credential_action: z.enum(["keep", "replace", "clear"]), credential: z.string().max(8192).refine(v => !/[\r\n\0]/.test(v)) })
  .refine(v => v.activate_native_source_id === undefined || v.enabled && v.financial_enabled
    && (v.preferences.balance_low || v.preferences.recommendation_changed || v.preferences.estimate_changed || v.alerts?.some(p => p.mail && ["wallet","expired","temporary","missed"].includes(p.kind))))
  .refine(v => v.activate_alerts_source_id === undefined || v.enabled && v.alerts?.some(p=>p.mail))
  .refine(v => v.credential_action === "replace" ? v.credential.length > 0 && (v.channel !== "resend" || /^[!-~]+$/.test(v.credential)) : v.credential === "");
const state = z.enum(["queued", "dispatching", "accepted", "failed", "unknown", "skipped"]);
const reason = z.enum(["QUEUED", "DISPATCHING", "TRANSPORT_ACCEPTED", "REMOTE_REJECTED", "TRANSPORT_UNAVAILABLE", "MESSAGE_INVALID", "TRANSPORT_OUTCOME_UNKNOWN", "REMOTE_PROTOCOL_UNKNOWN", "CHANNEL_INCOMPLETE", "CHANNEL_DISABLED", "EVENT_DISABLED", "DUPLICATE_WINDOW", "CONFIGURATION_CHANGED", "SUBJECT_CHANGED", "SECRET_STORAGE_UNAVAILABLE", "ACTOR_UNAVAILABLE", "TEMPORARY_EVENT_UNAVAILABLE", "FINANCIAL_NOT_ACTIVATED", "FINANCIAL_EVENT_UNAVAILABLE", "WORKER_INTERRUPTED", "ACCEPTED", "FAILED", "UNKNOWN", "SKIPPED"]);
const simulatedEventReason = { balance_low: "SIMULATED_BALANCE_BELOW_TARGET", recommendation_changed: "SIMULATED_RECOMMENDATION_CHANGED", estimate_changed: "SIMULATED_ESTIMATE_CAPACITY_CHANGED" } as const;
const nativeEventReason = { balance_low: "NATIVE_BALANCE_BELOW_ISSUANCE", recommendation_changed: "NATIVE_RECOMMENDATION_CHANGED", estimate_changed: "NATIVE_ESTIMATE_CAPACITY_CHANGED" } as const;
const eventReason = z.enum(["OPERATION_OPEN","OPERATION_RECOVERED","EXPLICIT_ADMINISTRATOR_TEST", "COLLECTION_READ_FAILED", "CONNECTION_UNAVAILABLE", "UPSTREAM_UNAUTHORIZED", "UPSTREAM_FORBIDDEN", "UPSTREAM_RATE_LIMITED", "UPSTREAM_UNAVAILABLE", "UPSTREAM_TIMEOUT", "INVALID_RESPONSE", "TEMPORARY_QUOTA_NEAR", "TEMPORARY_QUOTA_EXHAUSTED", ...Object.values(simulatedEventReason), ...Object.values(nativeEventReason)]);
const details = z.strictObject({ config_revision: revision, channel: z.enum(["smtp", "resend"]), from: emptyOrAddress, recipient: emptyOrAddress, subject: z.string().max(128), body: z.string().max(2048), event_reason: eventReason, event_key: z.string().regex(/^(operation:[A-Za-z0-9_-]{22}:[a-z]+:[1-9]\d*|test:[A-Za-z0-9_-]{22}|collection:[1-9]\d{0,18}|temporary:[A-Za-z0-9_-]{22}:[A-Za-z0-9_-]{22}:[A-Za-z0-9_-]{22}:temporary_(?:near|exhausted):[1-9]\d{0,18}|financial:(?:balance_low|recommendation_changed|estimate_changed):[1-9]\d{0,18}:(?:0|[1-9]\d{0,18})|financial:native:(?:balance_low|recommendation_changed|estimate_changed):[0-9a-f]{64})$/), actor_id: objectID.nullable(), provider_id: z.string().regex(/^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/).nullable() });
export const notification = z.strictObject({
  id: revision, kind: z.enum(["operation","test", "collection_failed", "temporary_near", "temporary_exhausted", "balance_low", "recommendation_changed", "estimate_changed"]), subject_type: z.enum(["system", "account", "participant"]), subject_id: z.union([objectID, z.literal("test")]), participant_id: objectID.nullable(),
  created_at: timestamp, started_at: timestamp.nullable(), finished_at: timestamp.nullable(), state, reason,
  visibility: z.enum(["administrator", "subject_summary"]), details: details.nullable(),
}).refine(v => {
  if ((v.visibility === "administrator") !== (v.details !== null)) return false;
  const wallet = v.kind === "balance_low" || v.kind === "recommendation_changed";
  if (v.kind === "operation" ? v.subject_type !== "system" || v.participant_id !== null || v.visibility !== "administrator" || !objectID.safeParse(v.subject_id).success : v.kind === "test" ? v.subject_type !== "system" || v.subject_id !== "test" : v.subject_type !== (wallet ? "participant" : "account") || !objectID.safeParse(v.subject_id).success) return false;
  if (wallet && v.participant_id !== v.subject_id || v.kind.startsWith("temporary_") && v.participant_id === null || v.kind === "estimate_changed" && v.participant_id !== null) return false;
  if (v.visibility === "subject_summary" && (v.kind === "test" || v.reason !== v.state.toUpperCase())) return false;
  if (v.visibility === "administrator") {
    const allowed: Record<z.infer<typeof state>, string[]> = { queued: ["QUEUED"], dispatching: ["DISPATCHING"], accepted: ["TRANSPORT_ACCEPTED"], failed: ["REMOTE_REJECTED", "TRANSPORT_UNAVAILABLE", "MESSAGE_INVALID"], unknown: ["TRANSPORT_OUTCOME_UNKNOWN", "REMOTE_PROTOCOL_UNKNOWN", "WORKER_INTERRUPTED"], skipped: ["CHANNEL_INCOMPLETE", "CHANNEL_DISABLED", "EVENT_DISABLED", "DUPLICATE_WINDOW", "CONFIGURATION_CHANGED", "SUBJECT_CHANGED", "SECRET_STORAGE_UNAVAILABLE", "ACTOR_UNAVAILABLE", "TEMPORARY_EVENT_UNAVAILABLE", "FINANCIAL_NOT_ACTIVATED", "FINANCIAL_EVENT_UNAVAILABLE"] };
    if (!allowed[v.state].includes(v.reason)) return false;
    if (v.state === "accepted" && v.details?.channel === "resend" && v.details.provider_id === null) return false;
  }
  if (v.details) {
    if ((v.kind === "test" || v.kind === "operation") !== (v.details.actor_id !== null)) return false;
    const key = v.details.event_key;
    if (v.kind === "operation") {
      const [prefix,id,kind] = key.split(":");
      if (prefix !== "operation" || id!==v.subject_id || !operationKind.safeParse(kind).success || !v.details.event_reason.startsWith("OPERATION_")) return false;
    } else if (v.details.event_reason.startsWith("OPERATION_")) return false;
    if (v.kind === "test" && (!key.startsWith("test:") || v.details.event_reason !== "EXPLICIT_ADMINISTRATOR_TEST")) return false;
    if (v.kind === "collection_failed" && (!key.startsWith("collection:") || /^(TEMPORARY_|SIMULATED_|NATIVE_|EXPLICIT_)/.test(v.details.event_reason))) return false;
    if (v.kind === "balance_low" || v.kind === "recommendation_changed" || v.kind === "estimate_changed") {
      const [domain, originOrKind, recordOrKind, previousOrDigest] = key.split(":");
      if (domain !== "financial") return false;
      if (originOrKind === "native") {
        if (recordOrKind !== v.kind || v.details.event_reason !== nativeEventReason[v.kind]) return false;
      } else if (originOrKind !== v.kind || (previousOrDigest === "0") !== (v.kind === "balance_low") || v.details.event_reason !== simulatedEventReason[v.kind]) return false;
    }
    if (v.kind.startsWith("temporary_") && (v.participant_id === null || !key.startsWith("temporary:") || key.split(":")[2] !== v.subject_id
      || key.split(":")[3] !== v.participant_id || key.split(":")[4] !== v.kind
      || v.details.event_reason !== (v.kind === "temporary_near" ? "TEMPORARY_QUOTA_NEAR" : "TEMPORARY_QUOTA_EXHAUSTED"))) return false;
  }
  const at = usageNanos(v.created_at), start = v.started_at === null ? null : usageNanos(v.started_at), end = v.finished_at === null ? null : usageNanos(v.finished_at);
  if (at === null || start !== null && start < at || end !== null && (end < at || start !== null && end < start)) return false;
  return v.state === "queued" ? start === null && end === null : v.state === "dispatching" ? start !== null && end === null : end !== null && (v.state !== "accepted" || start !== null);
});
export const notificationQuery = z.strictObject({ start_at: emptyOrTime, end_at: emptyOrTime, kind: z.enum(["", "operation","test", "collection_failed", "temporary_near", "temporary_exhausted", "balance_low", "recommendation_changed", "estimate_changed"]), participant_id: emptyOrID, subject_type: z.enum(["", "system", "account", "participant"]), subject_id: z.union([emptyOrID, z.literal("test")]), state: z.union([z.literal(""), state]), after: count, limit: z.number().int().min(1).max(100) }).refine(v => {
  if (v.subject_id && (!v.subject_type || v.subject_id === "test" && v.subject_type !== "system")) return false;
  if (!v.start_at || !v.end_at) return v.start_at === v.end_at;
  const start = usageNanos(v.start_at), end = usageNanos(v.end_at);
  return start !== null && end !== null && end > start && end - start <= 31n * 86400n * 1000000000n;
});
const page = z.strictObject({ notifications: z.array(notification).max(100), next_after: revision.nullable() }).refine(v => v.notifications.every((row, index) => { const previous = v.notifications[index - 1]; return previous === undefined || BigInt(row.id) > BigInt(previous.id) && row.visibility === previous.visibility; }) && (v.next_after === null || v.notifications.at(-1)?.id === v.next_after));
const base = oc.errors({ BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData }, FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData }, NOT_FOUND: { status: 404, data: authErrorData }, CONFLICT: { status: 409, data: authErrorData }, TOO_MANY_REQUESTS: { status: 429, data: authErrorData }, SECRET_STORAGE_UNAVAILABLE: { status: 503, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData } });
export const notificationOutputs = { configuration: notificationConfiguration, test: notification, get: notification, list: page };
export const notificationsContract = {
  configuration: base.route({ method: "POST", path: "/api/v1/notifications/config" }).input(z.strictObject({})).output(notificationConfiguration),
  save: base.route({ method: "POST", path: "/api/v1/notifications/config/update" }).input(notificationSaveInput).output(notificationConfiguration),
  test: base.route({ method: "POST", path: "/api/v1/notifications/test" }).input(z.strictObject({ request_id: objectID, revision })).output(notification),
  get: base.route({ method: "POST", path: "/api/v1/notifications/get" }).input(z.strictObject({ id: revision })).output(notification),
  list: base.route({ method: "POST", path: "/api/v1/notifications/list" }).input(notificationQuery).output(page),
};
export type Notification = z.infer<typeof notification>;
export type NotificationConfiguration = z.infer<typeof notificationConfiguration>;
