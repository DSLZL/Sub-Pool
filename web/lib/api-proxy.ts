import { randomUUID, timingSafeEqual } from "node:crypto";
import { request as httpRequest } from "node:http";
import { request as httpsRequest } from "node:https";
import { isIP } from "node:net";
import { Readable, Writable } from "node:stream";
import { fallbackORPCErrorStatus } from "@orpc/client";
import { ZodType } from "zod";
import { accountsContract, accountsVersion } from "@sub-pool/contracts/accounts";
import { apiKeysContract, apiKeysVersion } from "@sub-pool/contracts/api-keys";
import { authContract, authErrorData, authVersion } from "@sub-pool/contracts/auth";
import { backupsContract, backupsOutputs, backupsVersion } from "@sub-pool/contracts/backups";
import { connectionContract, connectionVersion, writeGrantUpdate } from "@sub-pool/contracts/connection";
import { dispatchControlContract, dispatchControlVersion, dispatchReadContract, dispatchVersion } from "@sub-pool/contracts/dispatch";
import { estimatesContract, estimatesVersion } from "@sub-pool/contracts/estimates";
import { helpContract, helpVersion } from "@sub-pool/contracts/help";
import { maintenanceContract, maintenanceVersion } from "@sub-pool/contracts/maintenance";
import { monitoringContract, monitoringOutputs, monitoringVersion } from "@sub-pool/contracts/monitoring";
import { notificationsContract, notificationsVersion } from "@sub-pool/contracts/notifications";
import { observationsContract, observationsVersion } from "@sub-pool/contracts/observations";
import { overviewContract, overviewVersion } from "@sub-pool/contracts/overview";
import { participantsContract, participantsVersion } from "@sub-pool/contracts/participants";
import { poolsContract, poolsVersion } from "@sub-pool/contracts/pools";
import { pricingContract, pricingVersion } from "@sub-pool/contracts/pricing";
import { securityContract, securityVersion } from "@sub-pool/contracts/security";
import { temporaryContract, temporaryVersion } from "@sub-pool/contracts/temporary";
import { usageContract, usageVersion } from "@sub-pool/contracts/usage";
import { usersContract, usersVersion } from "@sub-pool/contracts/users";
import { walletApplicationsContract, walletApplicationsVersion } from "@sub-pool/contracts/wallet-applications";
import { walletsContract, walletsVersion } from "@sub-pool/contracts/wallets";
import { appendRequestId, contractMismatchMessage, requestIdHeader, validRequestId } from "./request-id";

type Config = { backendOrigin: string; publicOrigin: string; allowLoopbackHTTP: boolean; sourceProxyKey?: string };
type ErrorMap = Readonly<Record<string, { status?: number; data?: unknown } | undefined>>;
type Route = { method: string; version: string; schema: ZodType; errors: ErrorMap };
type Procedure = { "~orpc": { route: { path?: string; method?: string }; outputSchema?: unknown; errorMap: ErrorMap } };
const MiB = 1024 * 1024;
const sourceProxyKeyPattern = /^[a-f0-9]{64}$/;
const backupIdentifier = /^[A-Za-z0-9_-]{21}[AQgw]$/;
const backupUpload = "/api/v1/backups/preflight-file";
const backupDownload = "/api/v1/backups/download";
const longBackupPaths = new Set([backupUpload, backupDownload, "/api/v1/backups/export", "/api/v1/backups/apply", "/api/v1/backups/preflight"]);

// The same contract defines the path, method, version and allowed response schemas.
// API-key machine operations stay off the console proxy; Go serves them directly.
const machineOnly = new Set(["/api/v1/usage/captures/list", "/api/v1/usage/captures/get", "/api/v1/wallet-applications/request"]);
const contracts: [version: string, contract: Record<string, Procedure>][] = [
  [overviewVersion, overviewContract], [monitoringVersion, monitoringContract], [authVersion, authContract], [usersVersion, usersContract],
  [connectionVersion, connectionContract], [accountsVersion, accountsContract], [participantsVersion, participantsContract], [usageVersion, usageContract],
  [poolsVersion, poolsContract], [observationsVersion, observationsContract], [estimatesVersion, estimatesContract], [walletsVersion, walletsContract],
  [walletApplicationsVersion, walletApplicationsContract], [notificationsVersion, notificationsContract], [temporaryVersion, temporaryContract],
  [pricingVersion, pricingContract], [dispatchVersion, dispatchReadContract], [dispatchControlVersion, dispatchControlContract],
  [apiKeysVersion, apiKeysContract], [securityVersion, securityContract], [maintenanceVersion, maintenanceContract],
  [backupsVersion, backupsContract], [helpVersion, helpContract],
];
// The session boundary runs before protected domain operations.
const sessionErrors = { PASSWORD_CHANGE_REQUIRED: authContract.renew["~orpc"].errorMap.PASSWORD_CHANGE_REQUIRED };
const backupDownloadErrors: ErrorMap = { ...sessionErrors, ...backupsContract.get["~orpc"].errorMap };
const routes = new Map<string, Route>([
  ["/health/ready", { method: "GET", version: monitoringVersion, schema: monitoringOutputs.readiness, errors: {} }],
  [backupUpload, { method: "POST", version: backupsVersion, schema: backupsOutputs.preflight,
    errors: { ...sessionErrors, ...backupsContract.preflight["~orpc"].errorMap } }],
]);
for (const [version, contract] of contracts) {
  for (const procedure of Object.values(contract)) {
    const { route: { path, method }, outputSchema, errorMap } = procedure["~orpc"];
    if (!path || !method || !(outputSchema instanceof ZodType)) throw new Error("Incomplete console contract");
    if (!machineOnly.has(path)) routes.set(path, { method, version, schema: outputSchema, errors: { ...sessionErrors, ...errorMap } });
  }
}
export const consoleRoutes: ReadonlyMap<string, Readonly<Route>> = routes;

// Body budgets. Full pool contracts carry up to 10,000 names; member and history pages keep the usual bound.
const exactResponseLimits = new Map<string, number>([
  ...["wallets/get", "wallets/history", "wallets/refresh", "wallets/breakdown", "estimates/current", "console/overview", "console/operations", "temporary/round", "temporary/rights",
    "participants/usage/view", "participants/usage/window", "participants/usage/history", "participants/usage/recorded"].map(path => ["/api/v1/" + path, 32 * MiB] as const),
  ...["pools/create", "pools/update", "pools/disable", "pools/get", "pools/contract"].map(path => ["/api/v1/" + path, 16 * MiB] as const),
  ["/api/v1/backups/list", MiB],
]);
const domainResponseLimits: [prefix: string, bytes: number][] = [
  ["/api/v1/pools/manual-issuance/", 32 * MiB],
  ["/api/v1/temporary/allowances/", 32 * MiB],
  ["/api/v1/maintenance/", 8 * MiB], ["/api/v1/temporary/", 8 * MiB], ["/api/v1/pricing/", 4 * MiB],
  ...["participants", "pools", "observations", "estimates", "wallets", "wallet-applications", "notifications"].map(domain => ["/api/v1/" + domain + "/", MiB] as [string, number]),
  ["/api/v1/auth/", 8192],
];
const responseLimit = (path: string) => exactResponseLimits.get(path) ?? domainResponseLimits.find(([prefix]) => path.startsWith(prefix))?.[1] ?? 256 * 1024;
const poolWrites = ["/api/v1/pools/create", "/api/v1/pools/update", "/api/v1/pools/manual-issuance/plan", "/api/v1/pools/manual-issuance/sources",
  "/api/v1/temporary/allowances/preview", "/api/v1/temporary/allowances/create"];
const requestLimit = (path: string) => poolWrites.includes(path) ? 2 * MiB
  : path.startsWith("/api/v1/auth/") || path === "/api/v1/connection/write-grants/update" || path === backupDownload ? 4096 : 65536;

export function trustedOrigin(value: string, allowLoopbackHTTP: boolean) {
  const url = new URL(value);
  if (url.origin !== value || url.username || url.password
    || url.protocol !== "https:" && !(allowLoopbackHTTP && url.protocol === "http:" && ["127.0.0.1", "[::1]"].includes(url.hostname))) {
    throw new Error("Invalid origin configuration");
  }
  return url;
}

export function rejected(status: number, requestId: string | null = null) {
  const code = status === 400 ? "BAD_REQUEST" : status === 401 ? "UNAUTHORIZED" : status === 403 ? "FORBIDDEN" : null;
  const message = appendRequestId("请核对原请求。", requestId);
  const body = code ? { defined: true, code, status, message, data: { retry_at: null } }
    : status === 502 && requestId ? { defined: false, code: "BAD_GATEWAY", status, message } : { message };
  const response = Response.json(body, { status, headers: { "Cache-Control": "no-store" } });
  if (requestId) response.headers.set(requestIdHeader, requestId);
  return response;
}

function contractMismatch(route: string, version: string, requestId: string | null) {
  const id = requestId ?? randomUUID().replaceAll("-", "");
  const data = { route, expected_version: version, request_id: id };
  console.error(JSON.stringify({ level: "error", event: "contract_mismatch", ...data }));
  return Response.json({
    defined: false, code: "CONTRACT_MISMATCH", status: 502,
    message: appendRequestId(contractMismatchMessage, id), data,
  }, {
    status: 502, headers: { "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", [requestIdHeader]: id },
  });
}

export async function boundedBody(stream: ReadableStream<Uint8Array> | null, limit: number) {
  const reader = stream?.getReader();
  const chunks: Uint8Array[] = [];
  let size = 0;
  if (reader) {
    try {
      for (;;) {
        const part = await reader.read();
        if (part.done) break;
        size += part.value.length;
        if (size > limit) throw new Error("Body exceeds limit");
        chunks.push(part.value);
      }
    } finally {
      await reader.cancel().catch(() => undefined);
      reader.releaseLock();
    }
  }
  const body = new Uint8Array(size);
  let offset = 0;
  for (const chunk of chunks) { body.set(chunk, offset); offset += chunk.length; }
  return body;
}

function backupRequest(url: URL, headers: Headers, body: Uint8Array | ReadableStream<Uint8Array> | undefined, signal: AbortSignal) {
  return new Promise<Response>((resolve, reject) => {
    const send = url.protocol === "https:" ? httpsRequest : httpRequest;
    const req = send(url, { method: "POST", headers: Object.fromEntries(headers), signal }, incoming => {
      const received = new Headers();
      for (let i = 0; i < incoming.rawHeaders.length; i += 2) received.append(incoming.rawHeaders[i], incoming.rawHeaders[i + 1]);
      const stream = Readable.toWeb(incoming, {
        strategy: { highWaterMark: 65536, size: (part: Uint8Array) => part.byteLength },
      }) as ReadableStream<Uint8Array>;
      try { resolve(new Response(stream, { status: incoming.statusCode, headers: received })); }
      catch (error) { incoming.destroy(); reject(error); }
    });
    req.on("error", reject);
    if (body instanceof ReadableStream) {
      void body.pipeTo(Writable.toWeb(req), { signal }).catch(error => req.destroy(error instanceof Error ? error : undefined));
    } else req.end(body);
  });
}

export async function proxyAPI(request: Request, config: Config, fetcher?: typeof fetch): Promise<Response> {
  let backend: URL, origin: URL;
  try {
    backend = trustedOrigin(config.backendOrigin, config.allowLoopbackHTTP);
    origin = trustedOrigin(config.publicOrigin, config.allowLoopbackHTTP);
  } catch { return rejected(503); }
  const url = new URL(request.url), path = url.pathname;
  const download = path === backupDownload, upload = path === backupUpload;
  const route = routes.get(path);
  if (!route && !download) return rejected(404);
  const expectedVersion = route?.version ?? backupsVersion;
  const authentication = path.startsWith("/api/v1/auth/");
  const action = authentication ? path.slice("/api/v1/auth/".length) : "";
  if (url.search || url.href.endsWith("?")) return rejected(400);
  const method = route?.method ?? "POST";
  if (request.method !== method) return rejected(405);
  if (method === "POST" && request.headers.get("origin") !== origin.origin) return rejected(403);
  const cookieName = origin.protocol === "https:" ? "__Host-sub_pool_session" : "sub_pool_dev_session";
  const cookies = (request.headers.get("cookie") ?? "").split(";").map(value => value.trim())
    .filter(value => value.split("=")[0]?.trim() === cookieName);
  const invalidCookie = cookies.length > 1 || cookies.length === 1 && !new RegExp(`^${cookieName}=[A-Za-z0-9_-]{43}$`).test(cookies[0] ?? "");
  if (invalidCookie && !(authentication && action === "login")) {
    const denied = rejected(401);
    denied.headers.set("Set-Cookie", `${cookieName}=; Path=/; Max-Age=0; HttpOnly; SameSite=Lax${origin.protocol === "https:" ? "; Secure" : ""}`);
    return denied;
  }
  const headers = new Headers();
  if (config.sourceProxyKey !== undefined) {
    if (!sourceProxyKeyPattern.test(config.sourceProxyKey)) return rejected(503);
    const proof = request.headers.get("x-sub-pool-proxy-key");
    if (!proof || !sourceProxyKeyPattern.test(proof)
      || !timingSafeEqual(Buffer.from(proof, "hex"), Buffer.from(config.sourceProxyKey, "hex"))) return rejected(403);
    const clientIP = request.headers.get("x-sub-pool-client-ip");
    if (!clientIP || clientIP.includes("%") || isIP(clientIP) === 0) return rejected(403);
    headers.set("X-Forwarded-For", clientIP);
  }
  if (cookies[0] && !invalidCookie) headers.set("Cookie", cookies[0]);
  let body: Uint8Array<ArrayBuffer> | ReadableStream<Uint8Array> | undefined;
  let downloadID = "";
  if (method === "POST") {
    const media = request.headers.get("content-type") ?? "";
    if (request.headers.has("content-encoding")) return rejected(400);
    headers.set("Origin", origin.origin);
    if (upload) {
      const id = request.headers.get("x-backup-request-id") ?? "";
      const length = request.headers.get("content-length");
      if (media.toLowerCase() !== "application/octet-stream" || !backupIdentifier.test(id) || !request.body
        || length !== null && (!/^[1-9]\d*$/.test(length) || !Number.isSafeInteger(Number(length)))) return rejected(400);
      headers.set("Content-Type", "application/octet-stream");
      headers.set("X-Backup-Request-ID", id);
      if (length !== null) headers.set("Content-Length", length);
      body = request.body;
    } else {
      const contentType = download ? "application/x-www-form-urlencoded" : "application/json";
      if (!(download
        ? /^application\/x-www-form-urlencoded(?:\s*;\s*charset=utf-8)?$/i.test(media)
        : /^application\/json(?:\s*;\s*charset=utf-8)?$/i.test(media))) return rejected(400);
      headers.set("Content-Type", contentType);
      try {
        body = await boundedBody(request.body, requestLimit(path));
        if (download || path === "/api/v1/connection/write-grants/update") {
          const input = new TextDecoder("utf-8", { fatal: true }).decode(body);
          if (download) {
            const form = new URLSearchParams(input);
            downloadID = form.get("id") ?? "";
            if (!backupIdentifier.test(downloadID) || form.getAll("id").length !== 1
              || form.getAll("plan_id").length > 1 || (form.has("plan_id") && !backupIdentifier.test(form.get("plan_id") ?? ""))
              || [...form.keys()].some(key => key !== "id" && key !== "plan_id")) return rejected(400);
          } else if (!writeGrantUpdate.safeParse(JSON.parse(input)).success) return rejected(400);
        }
      } catch { return rejected(400); }
    }
  } else if (request.body) return rejected(400);
  let requestId: string | null = null;
  const invalidResponse = () => contractMismatch(path, expectedVersion, requestId);
  const longBackup = longBackupPaths.has(path);
  try {
    const target = new URL(path, backend);
    const init: RequestInit & { duplex?: "half" } = {
      method, headers, body, cache: "no-store", redirect: "error", credentials: "omit",
      signal: longBackup ? request.signal : AbortSignal.any([request.signal, AbortSignal.timeout(12_000)]),
    };
    if (upload) init.duplex = "half";
    const response = longBackup && !fetcher ? await backupRequest(target, headers, body, request.signal) : await (fetcher ?? fetch)(target.href, init);
    requestId = validRequestId(response.headers.get(requestIdHeader));
    if (download && response.status === 200) {
      const type = response.headers.get("content-type");
      const size = response.headers.get("content-length") ?? "";
      const digest = response.headers.get("x-backup-sha256") ?? "";
      const disposition = `attachment; filename="sub-pool-${downloadID}.spbak"`;
      if (!response.body || type !== "application/octet-stream" || response.headers.has("content-encoding")
        || response.headers.get("content-disposition") !== disposition || !/^[1-9]\d*$/.test(size)
        || !/^[a-f0-9]{64}$/.test(digest) || response.headers.has("set-cookie")) {
        await response.body?.cancel();
        return rejected(502, requestId);
      }
      const result = new Response(response.body, { headers: {
        "Content-Type": type, "Content-Disposition": disposition, "Content-Length": size,
        "X-Backup-SHA256": digest, "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
      } });
      if (requestId) result.headers.set(requestIdHeader, requestId);
      return result;
    }
    const bytes = await boundedBody(response.body, responseLimit(path));
    let raw: unknown;
    try { raw = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes)); }
    catch { return invalidResponse(); }
    let value: unknown;
    if (path === "/health/ready") {
      const ready = monitoringOutputs.readiness.safeParse(raw);
      if (!ready.success || response.status !== (ready.data.status === "ok" ? 200 : 503)) return invalidResponse();
      value = ready.data;
    } else if (response.status === 200) {
      const output = route?.schema.safeParse(raw);
      if (!output?.success) return invalidResponse();
      value = output.data;
    } else {
      if (typeof raw !== "object" || raw === null || !("code" in raw) || !("data" in raw) || !("status" in raw)
        || !("defined" in raw) || raw.defined !== true || typeof raw.code !== "string") return invalidResponse();
      const errors = route?.errors ?? backupDownloadErrors;
      const error = Object.hasOwn(errors, raw.code) ? errors[raw.code] : undefined;
      if (!error || fallbackORPCErrorStatus(raw.code, error.status) !== response.status || raw.status !== response.status) return invalidResponse();
      const schema = error.data ?? authErrorData;
      if (!(schema instanceof ZodType)) return invalidResponse();
      const data = schema.safeParse(raw.data);
      if (!data.success) return invalidResponse();
      value = { defined: true, code: raw.code, status: response.status, message: appendRequestId("请核对原请求。", requestId), data: data.data };
    }
    const result = Response.json(value, { status: response.status, headers: { "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff" } });
    if (requestId) result.headers.set(requestIdHeader, requestId);
    const issued = response.headers.getSetCookie();
    if (issued.length > 1) return rejected(502, requestId);
    const issuesCookie = authentication && ["login", "logout", "password"].includes(action);
    if (response.status === 200 && issued.length !== Number(issuesCookie)
      || response.status !== 200 && issued.length > 0 && response.status !== 401) return rejected(502, requestId);
    if (issued[0]) {
      const cookie = issued[0];
      if (response.status !== 200 && !cookie.startsWith(cookieName + "=;")) return rejected(502, requestId);
      if (cookie.length > 512 || !new RegExp(`^${cookieName}=(?:[A-Za-z0-9_-]{43})?;`).test(cookie) || /;\s*domain=/i.test(cookie)
        || !/;\s*path=\/(?:;|$)/i.test(cookie) || !/;\s*httponly(?:;|$)/i.test(cookie)
        || !/;\s*samesite=lax(?:;|$)/i.test(cookie) || origin.protocol === "https:" && !/;\s*secure(?:;|$)/i.test(cookie)) return rejected(502, requestId);
      result.headers.append("Set-Cookie", cookie);
    }
    return result;
  } catch { return rejected(502, requestId); }
}

export function forwardAPI(request: Request) {
  return proxyAPI(request, {
    backendOrigin: process.env.SUB_POOL_BACKEND_ORIGIN ?? "",
    publicOrigin: process.env.SUB_POOL_PUBLIC_ORIGIN ?? "",
    allowLoopbackHTTP: process.env.SUB_POOL_ALLOW_LOOPBACK_HTTP === "true",
    sourceProxyKey: process.env.SUB_POOL_SOURCE_PROXY_KEY,
  });
}
