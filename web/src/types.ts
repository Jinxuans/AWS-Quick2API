// Shapes of the /admin/* API the console reads. Fields are the server's.

export type AccountState =
  | "available"
  | "rate_limited"
  | "session_quota"
  | "monthly_quota"
  | "subscription_expired"
  | "auth"
  | "disabled";

export interface QuotaInfo {
  monthly_used: number;
  monthly_limit: number;
  monthly_percent: number;
  monthly_resets_at?: number;
  /** Monthly allowance is the enterprise plan entitlement; exceeding it is billable overage, not a hard stop. */
  monthly_soft?: boolean;
  /** Second monthly overage window, when Quick returns both monthly and overage_monthly. */
  overage_used?: number;
  overage_limit?: number;
  overage_percent?: number;
  overage_resets_at?: number;
  session_used: number;
  session_limit: number;
  session_percent: number;
  session_resets_at?: number;
  session_resume_in_minutes?: number;
  subscription_type?: string;
  trial_status?: string;
  /** When the free trial ends (Unix seconds); no quota after it. */
  trial_expires_at?: number;
  updated_at: number;
}

/** What the gateway found an account keeping across conversations. */
export interface IsolationInfo {
  checked_at: number;
  files_removed: number;
  files_failed?: number;
  empty_folders: number;
  memories_reset: number;
}

export interface CloudSkills {
  enabled: string[];
  total: number;
  checked_at: number;
}

export interface OutpostInfo {
  checked_at: number;
  total: number;
  online: number;
  gateway: number;
  empty: number;
  official: number;
  other: number;
  removable: number;
  removed: number;
}

export interface Account {
  id: string;
  email?: string;
  display_name?: string;
  disabled: boolean;
  region: string;
  /** "gateway" for an enterprise SSO account; absent or "social" otherwise. */
  provider?: string;
  /** Plan edition discovered from Quick (for example ENTERPRISE). */
  edition?: string;
  tenant_host?: string;
  proxy?: string;
  access_expires_in_sec: number;
  refresh_expires_in_sec?: number;
  cooldown_remaining_sec: number;
  cooldown_kind?: string;
  cooldown_until?: string;
  last_error?: string;
  auth_state?: string;
  has_refresh_token: boolean;
  quota?: QuotaInfo;
  /** Age of the quota reading in seconds; absent when never read. */
  quota_age_sec?: number;
  cloud_skills?: CloudSkills;
  cloud_skills_restorable?: number;
  cloud_skills_manual?: boolean;
  preload?: { samples: number; miss_percent: number };
  outposts?: OutpostInfo;
  /** True while the gateway reads or cleans this account's device records. */
  outposts_busy?: boolean;
  isolation?: IsolationInfo;
  tags?: string[];
  note?: string;
  /** API key that exclusively owns this account; absent when it is in the global pool. */
  bound_key?: { id: string; masked?: string; name?: string };
  state: AccountState;
}

export interface PoolAlert {
  id: string;
  level: "critical" | "warning" | "info";
  title: string;
  detail?: string;
  count: number;
  state?: AccountState;
  mode?: string;
  recent_model?: string;
  majority_model?: string;
}

export interface UpstreamHealth {
  window_sec: number;
  requests: number;
  server_errors: number;
  throttled: number;
  error_rate: number;
  ttft_p50_ms: number;
  ttft_p95_ms: number;
  status: "ok" | "degraded" | "idle";
}

export interface PoolSummary {
  total: number;
  states: Record<AccountState, number>;
  quota: {
    monthly_used: number;
    monthly_limit: number;
    session_used: number;
    session_limit: number;
    accounts_with_quota: number;
  };
  regions: Record<string, number>;
  next_reset_at?: number;
  next_retry_at?: number;
  refresh_expiring_soon: number;
  /** Accounts whose free trial ends within 7 days, and the earliest end. */
  trial_ending_soon?: number;
  trial_ends_at?: number;
  /** Accounts per tag. */
  tags?: Record<string, number>;
  /** Accounts whose device records are being read or cleaned right now. */
  outposts_busy?: number;
  alerts: PoolAlert[];
  generated_at: number;
  active_connections?: number;
  active_sessions?: number;
  upstream?: UpstreamHealth;
}

export interface AccountList {
  total: number;
  matched: number;
  page: number;
  page_size: number;
  pages: number;
  items: Account[];
  summary: PoolSummary;
}

export interface AccountQuery {
  q: string;
  state: AccountState[];
  region: string;
  sort: string;
  order: "asc" | "desc";
  page: number;
  page_size: number;
}

export interface BulkResult {
  status: string;
  action: string;
  requested: number;
  succeeded: number;
  changed: number;
  skipped: number;
  failed: { id: string; error: string }[];
  failed_total?: number;
  /** clean-outposts only: accounts skipped because their records were in use, or they are disabled or signed out. */
  busy?: number;
  unusable?: number;
}

export interface RequestRecord {
  id: string;
  timestamp: number;
  model: string;
  requested_model?: string;
  served_model?: string;
  account_id?: string;
  stream: boolean;
  tool_calls?: number;
  status: string;
  http_status: number;
  latency_ms: number;
  ttft_ms?: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_tokens: number;
  cost_usd?: number;
  /** The gateway's own count, kept for every key; absent when Quick reported no usage. */
  local?: TokenCount;
  /** The key was charged `local`, not what Quick reported. */
  billed_local?: boolean;
  session_id?: string;
  session_new?: boolean;
  cached?: boolean;
  warm?: boolean;
}

export interface TokenCount {
  input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  output_tokens: number;
  total_tokens: number;
}

export interface Totals {
  requests: number;
  success: number;
  errors: number;
  rate_limited: number;
  stream_requests: number;
  tool_call_requests: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_tokens: number;
  cache_hit_rate_percent: number;
  success_rate_percent: number;
  avg_latency_ms: number;
  cost_usd: number;
  reply_cache_hits: number;
  warm_spare_hits: number;
}

export interface ModelStats {
  model: string;
  requests: number;
  success: number;
  errors: number;
  stream_requests: number;
  tool_call_requests: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_tokens: number;
  cache_hit_rate_percent: number;
  avg_latency_ms: number;
  cost_usd: number;
  last_used_at: number;
}

export interface AccountUsage {
  account_id: string;
  requests: number;
  success: number;
  errors: number;
  rate_limited: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_tokens: number;
  avg_latency_ms: number;
  last_used_at: number;
}

export interface HourlyBucket {
  hour_unix: number;
  requests: number;
  errors: number;
  input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  output_tokens: number;
}

export interface ServedMode {
  mode: string;
  total: number;
  majority: string;
  models: Record<string, number>;
}

export interface ServedAccountModel {
  account_id: string;
  mode: string;
  model: string;
}

export interface ServedModels {
  modes: ServedMode[];
  accounts: ServedAccountModel[];
}

/** One page of GET /admin/requests: the persistent request history, newest first. */
export interface RequestsPage {
  entries: RequestRecord[];
  /** Pass back as `cursor` for the next older page; "" when there is nothing older. */
  next_cursor: string;
  retention_days: number;
  /** The scan stopped at its per-request cap before the page filled; next_cursor continues from there. */
  scan_limited: boolean;
}

/** One request GET /admin/requests/inflight reports as running right now. */
export interface InFlightRequest {
  id: string;
  /** Unix seconds. */
  started_at: number;
  /** Computed by the server when it answered. */
  elapsed_ms: number;
  model: string;
  /** "" until an attempt has picked an account. */
  account_id: string;
  stream: boolean;
  /** "" when the conversation log is off. */
  session_id: string;
}

/** GET /admin/requests/inflight: oldest first, at most 200 entries; `total` counts all of them. */
export interface InFlightResponse {
  in_flight: InFlightRequest[];
  total: number;
  /** Unix milliseconds. */
  server_time: number;
}

export interface Metrics {
  started_at: number;
  /** When the statistics began: first start or last reset; they survive restarts. */
  counting_since: number;
  uptime_sec: number;
  active_turns: number;
  totals: Totals;
  by_model: ModelStats[];
  by_account: AccountUsage[];
  hourly: HourlyBucket[];
  recent: RequestRecord[];
}

export interface Capacity {
  monthly_units_left: number;
  burn_per_hour: number;
  /** History behind the burn rate, capped at 6; below 1 means "not enough data". */
  burn_window_hours: number;
  /** null until an hour of history exists or while nothing is burning. */
  runway_hours: number | null;
  next_reset_at?: number;
  next_reset_units: number;
  accounts_without_reading: number;
}

export interface StatusInfo {
  version: string;
  commit?: string;
  active_connections: number;
  active_sessions: number;
  request_log: boolean;
  admin_session: boolean;
  upstream?: UpstreamHealth;
  served_models?: ServedModels;
  capacity?: Capacity;
}

/** GET /admin/update/check: the latest GitHub release against the running build. */
export interface UpdateInfo {
  current?: string;
  current_known?: boolean;
  platform?: string;
  repo?: string;
  latest?: string;
  available?: boolean;
  has_package?: boolean;
  can_install?: boolean;
  install_error?: string;
  applying?: boolean;
  apply_failure?: string;
  seamless?: boolean;
  error?: string;
  error_code?: string;
  notes?: string;
  url?: string;
  published_at?: string;
  checked_at?: number;
}

export interface LogEntry {
  seq: number;
  time: string;
  level: string;
  tag: string;
  message: string;
}

export interface LogPage {
  entries: LogEntry[];
  latest_seq: number;
  total_buffered: number;
  tags: string[];
}

/** What an account, or an account's use of one model, did (/admin/usage/accounts). */
export interface UseStats {
  requests: number;
  success: number;
  errors: number;
  rate_limited: number;
  stream_requests: number;
  tool_call_requests: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_tokens: number;
  cache_hit_rate_percent: number;
  /** Zero for the pre-breakdown row: those requests were counted without a price. */
  cost_usd: number;
  /** Request to end of reply, all requests. */
  latency_ms: number;
  avg_latency_ms: number;
  /** Requests that produced output; ttft_ms and output_ms are the two parts of their time. */
  timed: number;
  ttft_ms: number;
  avg_ttft_ms: number;
  output_ms: number;
  avg_output_ms: number;
  last_used_at: number;
}

export interface ModelUse extends UseStats {
  /** What the account did before per-model records existed: no model, no cost, no time split. */
  legacy?: boolean;
  model: string;
}

export interface AccountUseRow extends UseStats {
  account_id: string;
  email?: string;
  display_name?: string;
  models: ModelUse[];
}

export interface AccountUseResponse {
  counting_since: number;
  /** Zero until the first request; later than counting_since after an upgrade. */
  breakdown_since: number;
  total: number;
  models: string[];
  accounts: AccountUseRow[];
}

/** /admin/usage/reconcile: quota readings against two fitted formulas, one for each counter. */
export interface Spread {
  median: number;
  p25: number;
  p75: number;
}

/** The fitted coefficients the gateway predicts with; the console prints these, never its own copy. */
export interface ReconcileModelParams {
  monthly: {
    first_weight: number;
    stream_weight: number;
    cache_read_tokens_per_sec: number;
    cache_write_tokens_per_sec: number;
    sec_per_unit: number;
  };
  session: {
    output_sec_per_token: number;
    cache_read_sec_per_token: number;
    cache_write_sec_per_token: number;
    sec_per_percent: number;
    window_hours: number;
  };
}

export interface ReconcileMonthlySummary {
  accounts: number;
  enough: number;
  windows: number;
  units: number;
  late_units: number;
  outside_windows: number;
  outside_units: number;
  predicted_units: number;
  ratio: number;
  spread: Spread;
}

export interface ReconcileSessionSummary {
  accounts: number;
  covered: number;
  samples: number;
  used_percent: number;
  predicted_percent: number;
  ratio: number;
  spread: Spread;
}

export interface ReconcileModelRow {
  model: string;
  accounts: number;
  windows: number;
  units: number;
  predicted_units: number;
  ratio: number;
}

export interface ReconcileModelUse {
  model: string;
  windows: number;
  units: number;
  predicted_units: number;
  ratio: number;
}

export interface ReconcileWindow {
  from: number;
  to: number;
  units: number;
  attempts: number;
  predicted_units: number;
  model?: string;
  late?: boolean;
}

export interface ReconcileMonthly {
  windows: number;
  units: number;
  late_units: number;
  outside_windows: number;
  outside_units: number;
  attempts: number;
  predicted_units: number;
  ratio: number;
  /** windows >= min_windows */
  enough: boolean;
  models: ReconcileModelUse[];
  /** Last 8. */
  recent: ReconcileWindow[];
}

export interface ReconcileSample {
  at: number;
  used_percent: number;
  predicted_percent: number;
}

export interface ReconcileSession {
  /** 5 h of attempt history exist. */
  covered: boolean;
  /** Unix time that history began. */
  covered_from: number;
  samples: number;
  used_percent: number;
  predicted_percent: number;
  ratio: number;
  last?: ReconcileSample;
  /** Last 8 covered samples. */
  recent: ReconcileSample[];
}

export interface ReconcileAccountRow {
  account_id: string;
  email?: string;
  display_name?: string;
  monthly: ReconcileMonthly;
  session: ReconcileSession;
}

export interface ReconcileResponse {
  counting_since: number;
  min_windows: number;
  model: ReconcileModelParams;
  monthly: ReconcileMonthlySummary;
  session: ReconcileSessionSummary;
  models: ReconcileModelRow[];
  total: number;
  accounts: ReconcileAccountRow[];
}
