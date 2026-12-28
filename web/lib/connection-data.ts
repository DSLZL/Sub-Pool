import { glossary, uiCopy } from "@/lib/glossary";
import { ORPCError } from "@orpc/client";
import { requestFailureText } from "./request-id";
import { authErrorData } from "@sub-pool/contracts/auth";
import type { ManagedAccount, ManagedAccountPage } from "@sub-pool/contracts/accounts";
import type { CapabilityCheck, ConnectionConfiguration, ConnectionImpact, ConnectionWriteCapability, ConnectionWriteGrants, DiscoveredAccount, Discovery, WalletWriteBlockReason } from "@sub-pool/contracts/connection";
import { defaultCollectionSeconds, monitoringConfig, type MonitoringConfig } from "@sub-pool/contracts/monitoring";
import { weeklyWalletApplyErrors, weeklyWalletRecalculationErrors } from "@sub-pool/contracts/pools";

export function monitoringDraft(policy: MonitoringConfig) {
  return { enabled: policy.enabled, interval: String(policy.interval_seconds / 60), boost: policy.near_reset_enabled,
    stale: String(policy.stale_after_seconds / 60), refreshOnChange: policy.refresh_on_change,
    nearLead: String(policy.near_reset_lead_seconds / 60), nearInterval: String(policy.near_reset_interval_seconds / 60),
    staleWarnings: policy.stale_warnings_enabled, usageEnabled: policy.usage_enabled ?? false,
    usageInterval: String((policy.usage_interval_seconds ?? policy.interval_seconds) / 60) };
}

export function minutePlan(draft: ReturnType<typeof monitoringDraft>) {
  const minutes = String(defaultCollectionSeconds / 60);
  return { ...draft, interval: minutes, usageInterval: minutes, nearInterval: minutes,
    stale: Number(draft.stale) < Number(minutes) ? minutes : draft.stale };
}

export function monitoringSave(policy: MonitoringConfig, draft: ReturnType<typeof monitoringDraft>) {
  // Preserve an untouched fractional-minute rendering as its exact saved seconds.
  const seconds = (value: string, saved: number) => /^\d+(?:\.\d+)?$/.test(value)
    ? value === String(saved / 60) ? saved : Number(value) * 60 : NaN;
  const { saved_at: _savedAt, ...saved } = policy;
  const input = { ...saved, enabled: draft.enabled, interval_seconds: seconds(draft.interval, policy.interval_seconds),
    stale_after_seconds: seconds(draft.stale, policy.stale_after_seconds), refresh_on_change: draft.refreshOnChange,
    near_reset_enabled: draft.boost, near_reset_lead_seconds: seconds(draft.nearLead, policy.near_reset_lead_seconds),
    near_reset_interval_seconds: seconds(draft.nearInterval, policy.near_reset_interval_seconds), stale_warnings_enabled: draft.staleWarnings };
  const originalUsageInterval = policy.usage_interval_seconds ?? policy.interval_seconds;
  if (policy.usage_enabled !== undefined || draft.usageEnabled || draft.usageInterval !== String(originalUsageInterval / 60)) {
    input.usage_enabled = draft.usageEnabled;
    input.usage_interval_seconds = seconds(draft.usageInterval, originalUsageInterval);
  }
  if (!monitoringConfig.safeParse({ ...input, saved_at: policy.saved_at }).success) throw new Error("Invalid monitoring preferences");
  return input;
}

export async function readConnectionImpact(read: () => Promise<ConnectionImpact>, config: ConnectionConfiguration) {
  const impact = await read();
  if (impact.source_id !== config.source_id || impact.revision !== config.revision) throw new Error("Connection impact binding changed");
  return impact;
}

export async function readManagedPages(read: (after: string) => Promise<ManagedAccountPage>, revision: string) {
  const accounts: ManagedAccount[] = [], ids = new Set<string>(), cursors = new Set<string>();
  let after = "";
  do {
    const page = await read(after);
    if (page.connection_revision !== revision) throw new Error("Connection changed during account read");
    for (const account of page.accounts) {
      if (ids.has(account.id)) throw new Error("Repeated managed account");
      ids.add(account.id); accounts.push(account);
    }
    if (page.next_after && cursors.has(page.next_after)) throw new Error("Repeated account cursor");
    if (page.next_after) cursors.add(page.next_after);
    after = page.next_after ?? "";
  } while (after);
  return accounts;
}

export async function readDiscoveredPages(read: (page: number) => Promise<Discovery>, sourceID: string, revision: string) {
  const accounts: DiscoveredAccount[] = [], ids = new Set<string>();
  let pageNumber = 1, total: string | null = null;
  for (;;) {
    const page = await read(pageNumber);
    if (page.source_id !== sourceID || page.revision !== revision || page.page !== pageNumber) throw new Error("Discovery binding changed");
    if (page.read.state !== "available") return { accounts: [], read: page.read };
    if (page.total === null || total !== null && total !== page.total) throw new Error("Discovery coverage changed");
    total = page.total;
    for (const account of page.accounts) {
      if (ids.has(account.upstream_id)) throw new Error("Repeated discovered account");
      ids.add(account.upstream_id); accounts.push(account);
    }
    if (page.next_page === null) {
      if (BigInt(accounts.length) !== BigInt(total)) throw new Error("Incomplete discovery coverage");
      return { accounts, read: page.read };
    }
    if (page.next_page !== pageNumber + 1) throw new Error("Invalid discovery continuation");
    pageNumber = page.next_page;
  }
}

const weeklyIssuanceMessages: Record<WalletWriteBlockReason, string> = {
  MONITORING_DISABLED: "定时采集已关闭，请先开启定时采集。",
  CONNECTION_NOT_CONFIGURED: "请先保存 Sub2API 连接。",
  CONNECTION_REVERIFICATION_REQUIRED: "请先重新测试 Sub2API 连接。",
  PARTICIPANT_OR_POOL_UNAVAILABLE: "参与者或额度池已不可用，请读取结果。",
  ISSUANCE_IN_PROGRESS: "该钱包正在处理发放，请稍后读取结果。",
  PENDING_ADJUSTMENT: "该钱包还有未结调整，请先核对调整记录。",
  ISSUANCE_PLAN_UNAVAILABLE: "当前发放方案不可用，请重新计算。",
  SOURCE_WRITE_GRANT_REQUIRED: "请先授权当前连接的钱包写入。",
  UPSTREAM_WRITES_DISABLED: "当前部署已停止上游写入。",
  BASIS_CHANGED: "建议已变化，请核对新方案后重新确认。",
  WALLET_FIELDS_UNVERIFIED: "该用户缺少近期可核验的钱包读数，请刷新钱包。",
  WRITE_MODE_UNVERIFIED: "无法确认 Sub2API 运行模式，请检查连接。",
  WRITE_MODE_SIMPLE: "Sub2API 为简化模式，无法发放。",
  MODE_PROBE_EMPTY: "Sub2API 模式探针未返回模型，无法确认可发放。",
  SETTINGS_UNREADABLE: "无法读取 Sub2API 设置，暂无法发放。",
  AFFILIATE_SETTINGS_UNVERIFIED: "Sub2API 返利设置不完整，暂无法发放。",
  AFFILIATE_REBATE_ACTIVE: "Sub2API 已开启管理员充值返利，暂无法发放。",
  UPSTREAM_BUSY: "Sub2API 写入繁忙，请稍后重新确认。",
  WRITE_PREFLIGHT_REQUIRED: "当前连接尚无写入能力检查结果，请测试已保存的连接。",
  WRITE_PREFLIGHT_STALE: "写入能力检查结果已过期，请测试已保存的连接。",
  SECRET_STORAGE_UNAVAILABLE: "当前部署无法读取已保存的连接凭据。",
};

export function weeklyWalletBlockText(reason: WalletWriteBlockReason) {
  return weeklyIssuanceMessages[reason];
}

const weeklyWalletErrors = { ...weeklyWalletApplyErrors, ...weeklyWalletRecalculationErrors };

export function connectionFailure(error: unknown, operation: "read" | "write" = "write") {
  const messages = {
    BAD_REQUEST: [400, "请核对连接。"],
    UNAUTHORIZED: [401, uiCopy.signIn],
    FORBIDDEN: [403, "需要管理员。"],
    CURRENT_PASSWORD_INVALID: [403, "密码错误。"],
    SOURCE_BLOCKED: [403, "访问被阻断。"],
    NOT_FOUND: [404, "对象变化，请重读。"],
    CONFLICT: [409, "数据变化，请重读。"],
    OBSERVATION_RANGE_UNVERIFIED: [409, "周期不符。"],
    PARTICIPANT_EXIT_BLOCKED: [409, "资金未结，无法退出。"],
    PARTICIPANT_EXIT_LIMIT: [409, "合同超限。"],
    POOL_CHANGE_BLOCKED: [409, "资金未结，未保存。"],
    POOL_MEMBER_LIMIT: [409, "合同最多 10,000 人。"],
    CONNECTION_NOT_CONFIGURED: [409, "先保存连接。"],
    CONNECTION_REVERIFICATION_REQUIRED: [409, "先测试连接。"],
    SECRET_STORAGE_UNAVAILABLE: [503, "凭据不可用。"],
    TOO_MANY_REQUESTS: [429, "请稍后重试。"],
  } as const;
  if (error instanceof ORPCError && error.defined) {
    if (Object.hasOwn(weeklyWalletErrors, error.code)) {
      const { status, data } = weeklyWalletErrors[error.code as keyof typeof weeklyWalletErrors];
      const parsed = data.safeParse(error.data);
      if (status === error.status && parsed.success) {
        const { reason } = parsed.data;
        return { status, reason, text: requestFailureText(error, weeklyIssuanceMessages[reason]) };
      }
    }
    if (Object.hasOwn(messages, error.code) && authErrorData.safeParse(error.data).success) {
      const [status, text] = messages[error.code as keyof typeof messages];
      if (status === error.status) return { status, text: requestFailureText(error, text) };
    }
  }
  return { status: 0, text: requestFailureText(error, operation === "read" ? uiCopy.readFailed : "核对原操作。") };
}

export function sourceWriteAvailability(
  configuration: ConnectionConfiguration | null,
  grants: ConnectionWriteGrants | null,
  capability: ConnectionWriteCapability,
): "authorized" | "closed" | "unknown" {
  if (!configuration || !grants || configuration.source_id !== grants.source_id || configuration.revision !== grants.connection_revision) return "unknown";
  if (!configuration.source_id || !configuration.credential_set || !configuration.credential_kind || !configuration.secret_storage_available || grants.upstream_writes_disabled) return "closed";
  const grant = grants.grants.find(entry => entry.capability === capability)?.grant;
  return grant?.revoked_at === null ? "authorized" : "closed";
}

export const capabilityNames: Record<CapabilityCheck["id"], string> = {
  health: "服务可达", "version.read": "部署版本", "accounts.read": "账号读取", "usage.read": "用量读取",
  "wallet.read": "钱包读取", "pricing.read": "计价读取", run_mode: "运行模式", management_auth: "管理认证",
  "quota.read": "额度查询", "wallet.write": "余额写入", "scheduling.write": "调度写入", "pricing.write": "计价写入",
};
const reasons: Record<CapabilityCheck["reason"], string> = {
  NOT_CONFIGURED: "未配置", VERIFIED_READ: "读取已验证", INVALID_RESPONSE: "格式错误",
  NETWORK_ERROR: "网络失败", TIMEOUT: "读取超时", REDIRECT_REFUSED: "拒绝重定向",
  UPSTREAM_BUDGET_UNAVAILABLE: "暂时无法检查请求限额，请稍后重试",
  UPSTREAM_BUDGET_CONFIGURATION: "服务实例的请求限额不一致，请管理员核对配置",
  UPSTREAM_ERROR: `${glossary.sub2api} 读取失败`, UNAUTHORIZED: "认证失败", FORBIDDEN: "读取被拒绝",
  COMPLIANCE_REQUIRED: `${glossary.sub2api}待管理员确认`, ROUTE_UNAVAILABLE: "接口不可用", RATE_LIMITED: `${glossary.sub2api}限流，请稍候`,
  MODE_REQUIRES_JWT: `${glossary.sub2api} 需管理员 JWT`, VERSION_UNVERIFIED: "读取已验证",
  MODE_PROBE_EMPTY: "模式探针未返回模型",
  MODE_PROBE_REQUIRED: "请重新测试连接以核对运行模式",
  NO_VISIBLE_RESOURCE: "无可见对象",
  NO_VERIFIED_ADMIN_READ: "管理权限待验", ACCOUNT_CHECK_REQUIRED: "逐账号核对", WRITE_NOT_PROBED: "写入未验证",
  PRICING_CHECK_REQUIRED: "计价待核对",
  PRICING_FIELDS_UNREPORTED: `${glossary.sub2api}缺计价字段`,
  VERIFIED_PASSIVE_QUOTA: "已确认额度",
  QUOTA_IDENTITY_UNVERIFIED: `当前账号的 ${glossary.sub2api}身份待核对`,
  QUOTA_WINDOW_UNVERIFIED: `${glossary.sub2api}缺有效窗口`,
  QUOTA_SNAPSHOT_STALE: "额度已过期",
  ATOMIC_BALANCE_REQUIRED: `尚无原生${glossary.balanceAdjustment}读回记录`,
  STANDARD_MODE_REQUIRED: `写入前核对${glossary.sub2api} 运行在 standard 模式`,
  CONTROL_BINDING_REQUIRED: "待设置写入",
  WRITE_EVIDENCE_REQUIRED: "缺读回记录",
  VERIFIED_WRITE: "写入已验证",
};
export function checkSummary(check: CapabilityCheck, version?: string | null) {
  return check.id === "version.read" && check.state === "available" && version
    ? `${glossary.sub2api} 版本 ${version}`
    : reasons[check.reason];
}

export function checkDetails(check: CapabilityCheck) {
  const target = check.id === "wallet.write" ? "用户" : check.id === "pricing.read" || check.id === "pricing.write" ? "分组" : uiCopy.account;
  return [
    check.http_status === null ? null : `HTTP ${check.http_status}`,
    check.latency_ms === null ? null : `${check.latency_ms} ms`,
    check.evidence ? `${target} #${check.evidence.upstream_id} · ${displayTime(check.evidence.verified_at, "UTC")}` : null,
  ].filter(Boolean).join(" · ");
}

export function checkText(check: CapabilityCheck, version?: string | null) {
  return [checkSummary(check, version), checkDetails(check)].filter(Boolean).join(" · ");
}

const timeFormats = new Map<string, Intl.DateTimeFormat>();

export function displayTime(value: string | null | undefined, timezone: string | null | undefined, mode: boolean | "short" = true) {
  if (!value) return uiCopy.noRecords;
  if (timezone === undefined) return "读取时区…";
  const zone = timezone ?? "UTC";
  try {
    let format = timeFormats.get(zone);
    if (!format) {
      format = new Intl.DateTimeFormat("zh-CN", { timeZone: zone, dateStyle: "short", timeStyle: "medium", hourCycle: "h23" });
      timeFormats.set(zone, format);
    }
    const instant = new Date(value);
    if (mode === "short") {
      const { month, day, hour, minute } = Object.fromEntries(format.formatToParts(instant).map(part => [part.type, part.value]));
      return `${month.padStart(2, "0")}-${day.padStart(2, "0")} ${hour}:${minute}`;
    }
    const result = format.format(instant);
    return mode ? result + " · " + zone : result;
  }
  catch { return mode === "short" ? "时间不可用" : value + " · UTC（时区不可用）"; }
}
