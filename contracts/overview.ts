import { oc } from "@orpc/contract";
import { z } from "zod";
import { managedAccount } from "./accounts";
import { authErrorData } from "./auth";
import { configuration } from "./connection";
import { dispatchControlOutputs } from "./dispatch";
import { monitoringOutputs } from "./monitoring";
import { usageNanos } from "./usage";
import { objectID, revision } from "./users";
import { walletRead } from "./wallets";

export const overviewVersion = "overview-v1";
const time = z.string().refine(value => usageNanos(value) !== null);
const count = z.number().int().min(0).max(Number.MAX_SAFE_INTEGER);
const after = z.union([z.literal(""), objectID]);
const wallet = z.object({
  id: objectID, name: z.string().min(1).max(120), enabled: z.boolean(),
  balance: walletRead.shape.balance.shape.value, frozen: walletRead.shape.frozen_balance.shape.value,
  read_at: time.nullable(), latest_id: revision.nullable(), attempted_at: time.nullable(),
  latest_available: z.boolean(), confirmed_id: revision.nullable(), references_current: z.boolean(),
  application_state: z.enum(["pending", "unknown", "applied", "rejected", "failed"]).nullable(),
}).strict().refine(row => (row.latest_id === null) === (row.attempted_at === null)
  && (!row.latest_available && !row.references_current || row.latest_id !== null)
  && (row.confirmed_id === null || row.latest_id !== null && BigInt(row.confirmed_id) <= BigInt(row.latest_id)));
export const overviewOutput = z.object({
  authority_revision: revision, connection_revision: revision.nullable(), checked_at: time,
  accounts: z.array(z.object({ account: managedAccount, observation: monitoringOutputs.account }).strict()).max(10000).nullable(),
  wallets: z.object({ rows: z.array(wallet).max(100), next_after: objectID.nullable() }).strict().nullable(),
  admin: z.object({
    connection: configuration, policy: monitoringOutputs.config, latest_run: monitoringOutputs.collect.nullable(),
    worker_seen_at: time.nullable(), worker_recent: z.boolean(), participant_ready: z.boolean().nullable(), pool_ready: z.boolean().nullable(),
  }).strict().nullable(),
  dispatch: z.object({ control: dispatchControlOutputs["/api/v1/dispatch/control"], pending: count, review: count }).strict().nullable(),
  pricing_review: count.nullable(),
}).strict().refine(value =>
  (!value.accounts || value.accounts.every(({ account, observation }) => account.id === observation.account_id)
    && new Set(value.accounts.map(row => row.account.id)).size === value.accounts.length)
  && (!value.wallets || new Set(value.wallets.rows.map(row => row.id)).size === value.wallets.rows.length
    && (value.wallets.next_after === null || value.wallets.rows.at(-1)?.id === value.wallets.next_after))
  && (!value.admin || value.admin.connection.revision === value.connection_revision)
  && (!value.dispatch || value.dispatch.control.connection_revision === value.connection_revision));

export const overviewContract = {
  get: oc.errors({
    BAD_REQUEST: { status: 400, data: authErrorData }, UNAUTHORIZED: { status: 401, data: authErrorData },
    FORBIDDEN: { status: 403, data: authErrorData }, SOURCE_BLOCKED: { status: 403, data: authErrorData },
    CONFLICT: { status: 409, data: authErrorData }, INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
  }).route({ method: "POST", path: "/api/v1/console/overview" })
    .input(z.object({ wallet_after: after }).strict()).output(overviewOutput),
};
export type ConsoleOverview = z.infer<typeof overviewOutput>;
