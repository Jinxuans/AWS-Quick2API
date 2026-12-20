import type { Account, AccountState, QuotaInfo } from "./types";
import { t } from "./i18n";

export function fmtNum(n: number | undefined | null): string {
  return (Number(n) || 0).toLocaleString("en-US");
}

/** Quota units (monthly agent minutes): whole numbers once large, one decimal while small. */
export function fmtUnit(n: number | undefined | null): string {
  const x = Number(n) || 0;
  return x >= 100 ? fmtNum(Math.round(x)) : String(Math.round(x * 10) / 10);
}

export function fmtCompact(n: number | undefined | null): string {
  const x = Number(n) || 0;
  if (x >= 1e9) return (x / 1e9).toFixed(2) + "B";
  if (x >= 1e6) return (x / 1e6).toFixed(2) + "M";
  if (x >= 1e3) return (x / 1e3).toFixed(1) + "K";
  return String(Math.round(x));
}

export function fmtDuration(sec: number): string {
  const s = Math.max(0, Math.floor(Number(sec) || 0));
  if (s < 60) return t("{s}秒", { s });
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 ? t("{m}分 {s}秒", { m, s: s % 60 }) : t("{m}分", { m });
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? t("{h}小时 {m}分", { h, m: m % 60 }) : t("{h}小时", { h });
  const d = Math.floor(h / 24);
  return h % 24 ? t("{d}天 {h}小时", { d, h: h % 24 }) : t("{d}天", { d });
}

/** Short form for table cells: the two most significant units, no spaces. */
export function fmtShortDuration(sec: number): string {
  const s = Math.max(0, Math.floor(Number(sec) || 0));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `${h}h${m % 60 ? String(m % 60).padStart(2, "0") + "m" : ""}`;
  return `${Math.floor(h / 24)}d${h % 24}h`;
}

export function fmtLatency(ms: number | undefined | null): string {
  const v = Number(ms) || 0;
  if (v <= 0) return "--";
  if (v >= 1000) return (v / 1000).toFixed(2) + "s";
  return Math.round(v) + "ms";
}

/** How long a finished request took: under a millisecond is "<1ms", not "--". */
export function fmtElapsed(ms: number | undefined | null): string {
  const v = Number(ms) || 0;
  return v < 1 ? "<1ms" : fmtLatency(v);
}

/** How long a request has been running, counting up each second: 12s, 2m 05s, 1h 03m. */
export function fmtRunning(ms: number | undefined | null): string {
  const s = Math.max(0, Math.floor((Number(ms) || 0) / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  const two = (n: number) => String(n).padStart(2, "0");
  if (m < 60) return `${m}m ${two(s % 60)}s`;
  return `${Math.floor(m / 60)}h ${two(m % 60)}m`;
}

/** Finished requests are "ok" or an error status; "interrupted" is a restart cutting a request off, a warning rather than a failure. */
export function statusTone(status: string): "ok" | "warn" | "err" {
  return status === "ok" ? "ok" : status === "interrupted" ? "warn" : "err";
}

/** A status as the reader sees it; one this console does not know renders as the raw string. */
export function statusText(status: string): string {
  return status === "interrupted" ? t("中断") : status;
}

/** Milliseconds as a short duration: 840ms, 12.40s, 3m, 2h05m. */
export function fmtMs(ms: number | undefined | null): string {
  const v = Number(ms) || 0;
  if (v <= 0) return "--";
  return v < 60_000 ? fmtLatency(v) : fmtShortDuration(v / 1000);
}

const pad = (n: number) => String(n).padStart(2, "0");

export function fmtClock(unixSec: number | undefined): string {
  if (!unixSec) return "--";
  const d = new Date(unixSec * 1000);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

/** "HH:MM" in the viewer's zone, for hour buckets. */
export function fmtHourMinute(unixSec: number): string {
  const d = new Date(unixSec * 1000);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function fmtDateTime(unixSec: number | undefined): string {
  if (!unixSec) return "--";
  const d = new Date(unixSec * 1000);
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function fmtFullDateTime(unixSec: number | undefined): string {
  if (!unixSec) return "--";
  const d = new Date(unixSec * 1000);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function fmtISOClock(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso.slice(11, 19);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function fmtBytes(n: number): string {
  const x = Number(n) || 0;
  if (x >= 1048576) return (x / 1048576).toFixed(1) + " MB";
  if (x >= 1024) return (x / 1024).toFixed(1) + " KB";
  return x + " B";
}

export function shortRef(id: string): string {
  const s = String(id || "");
  return s.length > 14 ? s.slice(0, 6) + "…" + s.slice(-6) : s;
}

export function pct(n: number, d: number): number {
  if (!d) return 0;
  return Math.max(0, Math.min(100, Math.round((n / d) * 100)));
}

export const STATE_ORDER: AccountState[] = [
  "available",
  "rate_limited",
  "session_quota",
  "monthly_quota",
  "subscription_expired",
  "auth",
  "disabled",
];

export const STATE_LABEL: Record<AccountState, string> = {
  available: t("可用"),
  rate_limited: t("限流退避"),
  session_quota: t("会话配额冷却"),
  monthly_quota: t("月度配额用尽"),
  subscription_expired: t("订阅过期"),
  auth: t("需重新登录"),
  disabled: t("已禁用"),
};

export const STATE_SHORT: Record<AccountState, string> = {
  available: t("可用"),
  rate_limited: t("限流"),
  session_quota: t("会话冷却"),
  monthly_quota: t("月配额"),
  subscription_expired: t("已过期"),
  auth: t("需登录"),
  // "禁用" alone is the verb on buttons ("Disable"), so the state badge uses the full "已禁用".
  disabled: t("已禁用"),
};

/** What an account's state means for the operator, one line. */
export const STATE_HINT: Record<AccountState, string> = {
  available: t("可以接收新请求"),
  rate_limited: t("被上游限流，稍后自动重试"),
  session_quota: t("会话配额用尽，窗口重置后恢复"),
  monthly_quota: t("月度配额用尽，下月重置后恢复"),
  subscription_expired: t("试用或订阅已过期，需要换号"),
  auth: t("令牌被撤销、账号被封或认证连续失败，需要重新登录"),
  disabled: t("已被手动禁用，不参与调度"),
};

export function accountName(a: Pick<Account, "email" | "display_name" | "id">): string {
  return a.email || a.display_name || shortAccountId(a.id);
}

/** Account ids are ARNs ending in the sign-in email; show that part. */
export function shortAccountId(id: string): string {
  if (!id) return "-";
  const tail = id.split("/").pop() || id;
  return tail;
}

/** Plan name from an account's stored edition when profile/usage has no subscription_type (enterprise accounts). */
export function formatEdition(edition: string | undefined): string {
  const v = (edition || "").trim().replace(/^QUICK_/i, "");
  if (!v) return "";
  const known: Record<string, string> = {
    ENTERPRISE: "Enterprise",
    PROFESSIONAL: "Professional",
    ESSENTIALS: "Essentials",
    PLUS: "Plus",
    MAX: "Max",
    FREE: "Free",
    STANDARD: "Standard",
  };
  return known[v.toUpperCase()] ?? v.toLowerCase().replace(/\b\w/g, (c: string) => c.toUpperCase());
}

export function formatPlanName(q: QuotaInfo | undefined): string {
  if (!q || !q.subscription_type) return "";
  return q.subscription_type
    .replace(/^QUICK_/i, "")
    .replace(/_FREE$/i, "")
    .replace(/_TRIAL$/i, "")
    .replace(/_/g, " ")
    .trim()
    .toLowerCase()
    .replace(/\b\w/g, (c: string) => c.toUpperCase());
}

export function formatPlan(q: QuotaInfo | undefined): string {
  const plan = formatPlanName(q);
  if (!plan) return "";
  const status = (q?.trial_status || "").toUpperCase();
  const trial = status === "ACTIVE" ? t("试用中") : status === "EXPIRED" ? t("试用已过期") : status === "ELIGIBLE" ? t("可试用") : "";
  return [plan, trial].filter(Boolean).join(" · ");
}

export const COOLDOWN_LABEL: Record<string, string> = {
  rate_limited: t("限流退避"),
  session_quota: t("会话配额冷却"),
  monthly_quota: t("月度配额用尽"),
  subscription_expired: t("试用/订阅过期"),
  auth_failed: t("认证失败冷却"),
};

export const PATH_LABEL: Record<string, string> = {
  reuse: t("复用云端会话"),
  reattach: t("接回休眠会话"),
  branch: t("分支接续"),
  recap: t("原生回顾"),
  import: t("新建会话并导入历史"),
  new: t("新建会话"),
};
export const REASON_LABEL: Record<string, string> = {
  hit: t("命中复用"),
  tool_ids: t("按工具调用 ID 复用"),
  compacted: t("客户端压缩了历史"),
  dormant: t("休眠后接回"),
  new: t("新对话"),
  unknown_parent: t("历史前缀未见过"),
  account_changed: t("换了账号"),
  in_use: t("会话正被占用"),
  forked: t("历史分叉"),
  expired: t("空闲超时"),
  evicted: t("容量淘汰"),
  invalidated: t("账号已失效"),
  missed: t("未命中"),
  closed: t("会话已关闭"),
  reattach_failed: t("休眠会话不可用"),
  directive: t("工具结果轮带请求选项"),
  stopped: t("回复被中断"),
};
export const RETRY_LABEL: Record<string, string> = {
  rotate_account: t("换号重试"),
  stale_conn: t("新会话重试"),
  auth_refresh: t("刷新 Token 后重试"),
  retry: t("原账号重试"),
};
export const STOP_LABEL: Record<string, string> = {
  stop: t("正常结束"),
  tool_calls: t("调用工具"),
  stop_sequence: t("命中停止词"),
  content_filter: t("内容过滤"),
};
export const CLOSE_LABEL: Record<string, string> = {
  pooled: t("放回会话池"),
  closed: t("会话未入池"),
  client_gone: t("客户端断开"),
  turn_failed: t("会话已关闭"),
  stop_sequence: t("命中停止词后关闭"),
  reply_cache: t("回复缓存命中，未开会话"),
};

// FNV-1a over the whole id, so sessions sharing a suffix still differ in colour.
export function sessionHue(id: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < id.length; i++) {
    h ^= id.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return (h >>> 0) % 360;
}
