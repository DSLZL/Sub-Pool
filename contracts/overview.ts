import { oc } from "@orpc/contract";
import { z } from "zod";
import { managedAccount } from "./accounts";
import { authErrorData } from "./auth";
import { configuration } from "./connection";
import { dispatchControl } from "./dispatch";
import { monitoringOutputs } from "./monitoring";
import { usageNanos } from "./usage";
import { objectID, revision } from "./users";
import { walletRead } from "./wallets";
import { operationKind } from "./notifications";

export const overviewVersion = "overview-v1";
const time = z.string().refine(value => usageNanos(value) !== null);
const count = z.number().int().min(0).max(Number.MAX_SAFE_INTEGER);
const after = z.union([z.literal(""), objectID]);
const wallet = z.strictObject({
  id: objectID, name: z.string().min(1).max(120), enabled: z.boolean(),
  balance: walletRead.shape.balance.shape.value, frozen: walletRead.shape.frozen_balance.shape.value,
  read_at: time.nullable(), latest_id: revision.nullable(), attempted_at: time.nullable(),
  latest_available: z.boolean(), confirmed_id: revision.nullable(), references_current: z.boolean(),
  application_state: z.enum(["pending", "unknown", "applied", "rejected", "failed"]).nullable(),
}).refine(row => (row.latest_id === null) === (row.attempted_at === null)
  && (!row.latest_available && !row.references_current || row.latest_id !== null)
  && (row.confirmed_id === null || row.latest_id !== null && BigInt(row.confirmed_id) <= BigInt(row.latest_id)));
const operationState = z.enum(["open","waiting","resolved"]);
const operation = z.strictObject({
  id:z.string().min(1).max(64), section:z.string(), kind:operationKind, source_id:objectID, restored:z.literal(true).optional(),
  participant_id:objectID.optional(), pool_id:objectID.optional(), account_id:objectID.optional(), application_id:revision.optional(),
  name:z.string(),record:z.string().optional(), round_id:objectID.optional(), start_at:time.optional(),end_at:time.optional(),
  reason:z.string(),state:operationState, action:z.enum(["weekly","receipt","sync","account","usage","cycle","calibrate","jobs","round","history"]),
  first_at:time,last_at:time,eligible_at:time.optional(),source_at:time.optional(),collected_at:time.optional(),attempt_at:time.optional(),next_at:time.optional(),
  result:z.string(),notice:z.boolean(),steps:z.array(z.strictObject({at:time,result:z.string(),reference:z.string().optional()})),
});
export const operationsPage = z.strictObject({entries:z.array(operation).max(100), total:count.nullable(), next_after:z.string().max(64).nullable(),unavailable:z.array(z.string())})
  .refine(v => (v.total===null) === !!v.unavailable.length && (v.total===null || v.total>=v.entries.length)
    && (v.next_after===null || v.next_after===v.entries.at(-1)?.id) && new Set(v.entries.map(r=>r.id)).size===v.entries.length);
export type OperationIssue = z.infer<typeof operation>;
export type OperationsPage = z.infer<typeof operationsPage>;

export const overviewOutput = z.strictObject({
  authority_revision: revision, connection_revision: revision.nullable(), checked_at: time,
  accounts: z.array(z.strictObject({ account: managedAccount, observation: monitoringOutputs.account })).max(10000).nullable(),
  wallets: z.strictObject({ rows: z.array(wallet).max(100), next_after: objectID.nullable() }).nullable(),
  admin: z.strictObject({
    connection: configuration, policy: monitoringOutputs.config, latest_run: monitoringOutputs.collect.nullable(),
    worker_seen_at: time.nullable(), worker_recent: z.boolean(), participant_ready: z.boolean().nullable(), pool_ready: z.boolean().nullable(),
  }).nullable(),
  dispatch: z.strictObject({ control: dispatchControl, pending: count, review: count }).nullable(),
  pricing_review: count.nullable(),
  operations: operationsPage.optional(),
  wallet_review: count.nullable().optional(),
}).refine(value =>
  (!value.accounts || value.accounts.every(({ account, observation }) => account.id === observation.account_id)
    && new Set(value.accounts.map(row => row.account.id)).size === value.accounts.length)
  && (!value.wallets || new Set(value.wallets.rows.map(row => row.id)).size === value.wallets.rows.length
    && (value.wallets.next_after === null || value.wallets.rows.at(-1)?.id === value.wallets.next_after))
  && (!value.admin || value.admin.connection.revision === value.connection_revision)
  && (!value.dispatch || value.dispatch.control.connection_revision === value.connection_revision));
export const overviewContract = {
  operations: oc.errors({
    BAD_REQUEST: {status:400,data:authErrorData}, UNAUTHORIZED:{status:401,data:authErrorData}, FORBIDDEN:{status:403,data:authErrorData},
    SOURCE_BLOCKED:{status:403,data:authErrorData}, CONFLICT:{status:409,data:authErrorData}, INTERNAL_SERVER_ERROR:{status:500,data:authErrorData},
  }).route({method:"POST",path:"/api/v1/console/operations"}).input(z.strictObject({state:operationState,after:z.string().max(64),limit:z.int().min(1).max(100)})).output(operationsPage),
  get: oc.errors({
    BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData },
    FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData },
    CONFLICT: { status: 409, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
  }).route({ method: "POST", path: "/api/v1/console/overview" })
    .input(z.strictObject({ wallet_after: after, include_operations:z.boolean().optional() })).output(overviewOutput),
};
export type ConsoleOverview = z.infer<typeof overviewOutput>;
