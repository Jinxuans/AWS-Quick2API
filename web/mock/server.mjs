// Development mock of the /admin API, shaped like the live pool (338 accounts,
// almost all out of monthly quota). `npm run dev:mock`, then `npm run dev`
// with QUICK2API_BACKEND=http://127.0.0.1:18090 (the default below).
import http from "node:http";

const PORT = Number(process.env.PORT || 18090);
const PASSWORD = process.env.MOCK_PASSWORD || "mock";

let seed = 20261205;
const rnd = () => {
  seed = (seed * 1664525 + 1013904223) >>> 0;
  return seed / 2 ** 32;
};
const pick = (a) => a[Math.floor(rnd() * a.length)];

const first = ["alice", "bob", "carol", "dave", "erin", "frank", "grace", "heidi", "ivan", "judy", "mallory", "nathan", "olivia", "peggy", "quentin", "rupert", "sybil", "trent", "ursula", "victor", "wendy", "xavier", "yvonne", "zack"];
const last = ["adams", "baker", "carter", "dixon", "evans", "foster", "gray", "hughes", "irwin", "jones", "kelly", "lopez", "moore", "nolan", "owens", "price"];
const domains = ["gmail.com", "icloud.com", "outlook.com", "proton.me", "example.org"];
const names = ["Chloe Castillo", "Nathan Jennings", "Maya Patel", "Liam O'Connor", "Sofia Rossi", "Noah Kim", "Ava Müller", "Ethan Park", "Mia Tanaka", "Lucas Silva"];
const now = () => Math.floor(Date.now() / 1000);

const PROFILE = {
  available: 38, rate_limited: 1, session_quota: 1, monthly_quota: 292, subscription_expired: 1, auth: 3, disabled: 2,
};

const accounts = [];
for (const [state, n] of Object.entries(PROFILE)) {
  for (let i = 0; i < n; i++) {
    const email = `${pick(first)}${rnd() < 0.5 ? "." : "_"}${pick(last)}${Math.floor(rnd() * 900)}@${pick(domains)}`;
    const acct = String(100000000000 + Math.floor(rnd() * 899999999999));
    const a = {
      id: `arn:aws:quicksight:us-east-1:${acct}:user/default/${email}`,
      email,
      display_name: rnd() < 0.85 ? pick(names) : "",
      disabled: state === "disabled",
      region: rnd() < 0.95 ? "us-east-1" : "eu-west-1",
      tenant_host: `qbs-cell${Math.floor(rnd() * 1e8).toString(16)}-c2f3.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev`,
      proxy: rnd() < 0.6 ? "http://proxy-" + Math.floor(rnd() * 20) + ".example.net:8080" : "",
      access_expires_in_sec: Math.floor(rnd() * 3500) - 200,
      refresh_expires_in_sec: rnd() < 0.05 ? 3600 * 20 : 3600 * 24 * 60,
      cooldown_remaining_sec: 0,
      has_refresh_token: true,
      state,
      _used: 0,
    };
    const monthlyUsed = state === "monthly_quota" ? 600 : Math.floor(rnd() * 420);
    a.quota = {
      monthly_used: monthlyUsed, monthly_limit: 600, monthly_percent: Math.round((monthlyUsed / 600) * 100),
      monthly_resets_at: Date.UTC(2027, 0, 1) / 1000,
      session_used: state === "session_quota" ? 100 : Math.floor(rnd() * 60), session_limit: 100,
      session_percent: state === "session_quota" ? 100 : 0,
      subscription_type: "QUICK_LITE_FREE_TRIAL", trial_status: state === "subscription_expired" ? "EXPIRED" : "ACTIVE",
      updated_at: now() - Math.floor(rnd() * 600),
    };
    if (state === "monthly_quota") {
      a.cooldown_remaining_sec = 3600 * 24 * 3 - Math.floor(rnd() * 3000);
      a.cooldown_kind = "monthly_quota";
      a.last_error = "monthly quota exhausted (600/600)";
    } else if (state === "rate_limited") {
      a.cooldown_remaining_sec = 90; a.cooldown_kind = "rate_limited"; a.last_error = "rate limited by upstream";
    } else if (state === "session_quota") {
      a.cooldown_remaining_sec = 1800; a.cooldown_kind = "session_quota"; a.last_error = "session quota exhausted";
    } else if (state === "subscription_expired") {
      a.cooldown_remaining_sec = 86400; a.cooldown_kind = "subscription_expired"; a.last_error = "subscription trial status=EXPIRED";
    } else if (state === "auth") {
      a.auth_state = "revoked"; a.last_error = "refresh token revoked";
    }
    if (a.cooldown_remaining_sec) a.cooldown_until = new Date(Date.now() + a.cooldown_remaining_sec * 1000).toISOString();
    if (rnd() < 0.5) a.preload = { samples: 4 + Math.floor(rnd() * 10), miss_percent: Math.floor(rnd() * 80) };
    accounts.push(a);
  }
}

const ORDER = ["available", "rate_limited", "session_quota", "monthly_quota", "subscription_expired", "auth", "disabled"];
const slim = ({ tenant_host, cloud_skills, outposts, _used, ...r }) => r;

function filtered(q) {
  const states = (q.get("state") || "").split(",").filter(Boolean);
  const regions = (q.get("region") || "").split(",").filter(Boolean);
  const text = (q.get("q") || "").toLowerCase();
  let rows = accounts.filter((a) => {
    if (states.length && !states.includes(a.state)) return false;
    if (regions.length && !regions.includes(a.region)) return false;
    if (!text) return true;
    return [a.email, a.display_name, a.id, a.proxy, a.region, a.last_error].some((f) => (f || "").toLowerCase().includes(text));
  });
  const sort = q.get("sort") || "email";
  const dir = q.get("order") === "desc" ? -1 : 1;
  const key = {
    email: (a) => (a.email || a.id).toLowerCase(),
    state: (a) => ORDER.indexOf(a.state),
    monthly_percent: (a) => a.quota?.monthly_percent ?? -1,
    session_percent: (a) => a.quota?.session_percent ?? -1,
    cooldown: (a) => a.cooldown_remaining_sec,
    access_expires: (a) => a.access_expires_in_sec,
    preload_miss: (a) => a.preload?.miss_percent ?? -1,
  }[sort];
  if (!key) return null;
  rows = rows.slice().sort((x, y) => (key(x) < key(y) ? -dir : key(x) > key(y) ? dir : x.id < y.id ? -1 : 1));
  return rows;
}

function summary() {
  const states = Object.fromEntries(ORDER.map((s) => [s, 0]));
  const regions = {};
  const quota = { monthly_used: 0, monthly_limit: 0, session_used: 0, session_limit: 0, accounts_with_quota: 0 };
  let refreshSoon = 0;
  for (const a of accounts) {
    states[a.state]++;
    regions[a.region] = (regions[a.region] || 0) + 1;
    if (a.disabled) continue;
    if (a.quota) {
      quota.accounts_with_quota++;
      quota.monthly_used += a.quota.monthly_used; quota.monthly_limit += a.quota.monthly_limit;
      quota.session_used += a.quota.session_used; quota.session_limit += a.quota.session_limit;
    }
    if (a.refresh_expires_in_sec > 0 && a.refresh_expires_in_sec < 72 * 3600) refreshSoon++;
  }
  const total = accounts.length;
  const live = total - states.disabled;
  const avail = states.available;
  const alerts = [];
  if (live > 0 && avail === 0) alerts.push({ id: "pool_empty", level: "critical", title: "没有可用账号", count: live, state: "monthly_quota" });
  else if (avail > 0 && avail < live && avail <= Math.max(3, Math.ceil(0.15 * live)))
    alerts.push({ id: "pool_low", level: "warning", title: "可用账号偏低", detail: `${live} 个账号中只有 ${avail} 个可用（${Math.floor((avail * 100) / live)}%）`, count: avail, state: "available" });
  if (states.monthly_quota)
    alerts.push({ id: "quota_exhausted", level: avail <= Math.max(3, Math.ceil(0.15 * live)) ? "warning" : "info", title: `${states.monthly_quota} 个账号月度配额已用尽`, detail: "最早 2027-01-01 00:00 UTC 恢复", count: states.monthly_quota, state: "monthly_quota" });
  if (states.auth) alerts.push({ id: "auth_attention", level: "warning", title: `${states.auth} 个账号需要重新登录`, count: states.auth, state: "auth" });
  if (states.subscription_expired) alerts.push({ id: "subscription_expired", level: "warning", title: `${states.subscription_expired} 个账号试用/订阅已过期`, count: states.subscription_expired, state: "subscription_expired" });
  if (refreshSoon) alerts.push({ id: "refresh_expiring", level: "info", title: `${refreshSoon} 个账号的刷新令牌 72 小时内到期`, count: refreshSoon });
  const rank = { critical: 0, warning: 1, info: 2 };
  alerts.sort((a, b) => rank[a.level] - rank[b.level]);
  const outposts_busy = [...outpostJobs.keys()].filter((id) => outpostJob(id)?.busy).length;
  return { total, states, quota, regions, next_reset_at: Date.UTC(2027, 0, 1) / 1000, refresh_expiring_soon: refreshSoon, outposts_busy, alerts, generated_at: now() };
}

function metrics() {
  const hourly = [];
  const base = Math.floor(Date.now() / 3600000) * 3600;
  for (let i = 23; i >= 0; i--) {
    const t = base - i * 3600;
    const d = new Date(t * 1000);
    const wave = 0.4 + 0.6 * Math.max(0, Math.sin(((d.getHours() - 6) / 24) * Math.PI * 2));
    const requests = Math.floor(rnd() * 90 * wave + 6);
    const errors = rnd() < 0.3 ? Math.floor(rnd() * 5) : 0;
    hourly.push({ hour_unix: t, label: String(d.getHours()).padStart(2, "0") + ":00", requests, errors, input_tokens: requests * 2400, cache_read_tokens: requests * 21000, cache_write_tokens: requests * 900, output_tokens: requests * 700 });
  }
  const models = ["quick-smart(high)", "quick-fast", "quick-smart", "claude-sonnet-4-5"];
  const by_model = models.map((m, i) => {
    const requests = Math.floor(1800 / (i + 1) + rnd() * 100);
    return { model: m, requests, success: requests - i * 4, errors: i * 4, stream_requests: Math.floor(requests * 0.8), tool_call_requests: Math.floor(requests * 0.5), input_tokens: requests * 2300, output_tokens: requests * 650, cache_read_tokens: requests * 20000, cache_write_tokens: requests * 800, total_tokens: requests * 23750, cache_hit_rate_percent: 84.5 - i * 6, avg_latency_ms: 4200 + i * 900, cost_usd: 0, last_used_at: now() - i * 120 };
  });
  const live = accounts.filter((a) => a.state === "available");
  const by_account = live.slice(0, 30).map((a, i) => ({ account_id: a.id, requests: 120 - i * 3, success: 118 - i * 3, errors: 2, rate_limited: i % 7 === 0 ? 1 : 0, input_tokens: 120000, output_tokens: 40000, cache_read_tokens: 900000, cache_write_tokens: 30000, total_tokens: 1090000 - i * 20000, avg_latency_ms: 3800 + i * 40, last_used_at: now() - i * 60 }));
  const recent = Array.from({ length: 50 }, (_, i) => {
    const a = live[i % Math.max(1, live.length)];
    const ok = rnd() > 0.1;
    const lat = Math.floor(2000 + rnd() * 9000);
    return { id: `chatcmpl-${(1e12 + i * 7919).toString(36)}`, timestamp: now() - i * 41, model: pick(models), served_model: "claude-sonnet-4-5", account_id: a?.id, stream: rnd() < 0.8, tool_calls: rnd() < 0.4 ? 2 : 0, status: ok ? "ok" : "upstream_error", http_status: ok ? 200 : 502, latency_ms: lat, ttft_ms: Math.floor(lat * 0.3), input_tokens: 2000 + Math.floor(rnd() * 3000), output_tokens: 300 + Math.floor(rnd() * 900), cache_read_tokens: 15000 + Math.floor(rnd() * 20000), cache_write_tokens: 800, total_tokens: 20000 + Math.floor(rnd() * 20000), session_id: "sess-" + (i % 9).toString(16).repeat(6), session_new: i % 9 === 0, cached: i === 4, warm: i % 5 === 0 };
  });
  const sum = (k) => by_model.reduce((s, m) => s + m[k], 0);
  const requests = sum("requests");
  return {
    started_at: now() - 3600 * 29, counting_since: now() - 86400 * 9, uptime_sec: 3600 * 29, active_turns: 2,
    totals: { requests, success: requests - 40, errors: 40, rate_limited: 3, stream_requests: sum("stream_requests"), tool_call_requests: sum("tool_call_requests"), input_tokens: sum("input_tokens"), output_tokens: sum("output_tokens"), cache_read_tokens: sum("cache_read_tokens"), cache_write_tokens: sum("cache_write_tokens"), total_tokens: sum("total_tokens"), cache_hit_rate_percent: 83.9, success_rate_percent: ((requests - 40) / requests) * 100, avg_latency_ms: 5120, cost_usd: 0, reply_cache_hits: 12, warm_spare_hits: 233 },
    by_model, by_account, hourly, recent,
  };
}

const logs = [];
const tags = ["chat", "admin", "quick", "auth", "warm"];
for (let i = 1; i <= 240; i++) {
  const level = rnd() < 0.06 ? "error" : rnd() < 0.15 ? "warn" : "info";
  logs.push({ seq: i, time: new Date(Date.now() - (240 - i) * 9000).toISOString(), level, tag: pick(tags), message: level === "error" ? `turn failed req=chatcmpl-${i.toString(36)}abc account=x upstream 502` : `turn ok req=chatcmpl-${i.toString(36)}abc account=${pick(first)}@gmail.com 5.${i % 10}s` });
}

const corpus = (() => {
  const topics = [
    ['user', 'Why does the Scheduler drop jobs when the queue is full? It happens every night around 03:00.'],
    ['assistant', 'The scheduler drops a job when its queue is full. Raise max_queue or add backpressure in submit().'],
    ['user', '登录接口偶尔返回 502，日志里只有一行 upstream error，帮我看看怎么排查。'],
    ['assistant', '先看登录失败的请求有没有换号重试；如果每次都落在同一个账号上，多半是该账号的令牌被撤销了。'],
    ['user', 'Run the migration and tell me if the Login table still has the old index.'],
    ['assistant', 'The login table has no old index anymore. migration 0042 dropped idx_login_user before the rename.'],
    ['user', 'TODO: remove the debug flag, then grep -r todo src/ to find the rest.'],
    ['assistant', JSON.stringify({ command: 'grep -rn TODO src/ | head -20' })],
    ['user', 'Summarize the incident: quota exhausted on 292 accounts at 00:00 UTC, pool fell to 12%.'],
    ['assistant', 'Incident summary: monthly quota reset is expected on the 1st; until then only 38 accounts can serve traffic.'],
  ];
  const out = [];
  for (let i = 0; i < 45; i++) {
    const [role, text] = topics[i % topics.length];
    out.push({ req: 'chatcmpl-' + (1e12 + i * 104729).toString(36), sid: 's_' + (900000 + (i % 7) * 31337).toString(16), t: Date.now() - i * 5400e3, role, reply: role === 'assistant', message: role === 'assistant' ? 1 : 0, block: 0, block_type: i % topics.length === 7 ? 'tool_use' : 'text', name: i % topics.length === 7 ? 'Bash' : '', text, detail: i % 11 !== 10 });
  }
  return out;
})();

function search(q, scope, since, limit) {
  const needle = q.toLowerCase();
  const hits = [];
  for (const m of corpus) {
    if (scope === 'input' && m.reply) continue;
    if (scope === 'reply' && !m.reply) continue;
    if (since && m.t < since * 1000) continue;
    const at = m.text.toLowerCase().indexOf(needle);
    if (at < 0) continue;
    let count = 0, from = 0;
    while ((from = m.text.toLowerCase().indexOf(needle, from)) >= 0 && count < 999) { count++; from += needle.length; }
    hits.push({ req: m.req, sid: m.sid, t: m.t, role: m.role, reply: m.reply, message: m.message, block: m.block, block_type: m.block_type, name: m.name || undefined, before: (at > 60 ? '…' : '') + m.text.slice(Math.max(0, at - 60), at), match: m.text.slice(at, at + needle.length), after: m.text.slice(at + needle.length, at + needle.length + 100) + (at + needle.length + 100 < m.text.length ? '…' : ''), count, detail: m.detail });
  }
  const cut = hits.slice(0, limit);
  return { q, hits: cut, scanned_files: 7, total_files: 7, scanned_bytes: 48213, truncated: hits.length > limit ? 'hits' : '', mode: 'all', content_days: 3, elapsed_ms: 12 };
}

const configFields = [
  { key: "listen_addrs", type: "list", value: [":18082"], apply: "restart", in_file: true, comment: "监听地址，修改后需要重启。" },
  { key: "debug", type: "bool", value: false, apply: "hot", in_file: true, comment: "输出调试日志。" },
  { key: "max_concurrent_turns", type: "int", value: 64, apply: "hot", in_file: true, comment: "同时处理的对话轮数上限。" },
  { key: "proxy_url", type: "string", value: "", apply: "hot", in_file: false, comment: "全局出口代理。" },
  { key: "user_locale", type: "string", value: "zh-CN", apply: "new_sessions", in_file: true, comment: "新会话使用的语言。" },
  { key: "request_log_content", type: "string", value: "errors", apply: "hot", in_file: true, comment: "请求正文记录模式：off、errors、all。" },
  { key: "self_update", type: "bool", value: true, apply: "hot", in_file: true, locked_by: "", comment: "允许在控制台一键更新。" },
];

// A cleanup the console started: it removes 40 records a second here, so the
// drawer's progress can be seen without waiting for a real gateway.
const outpostJobs = new Map();
function outpostJob(id) {
  const job = outpostJobs.get(id);
  if (!job) return null;
  const removed = Math.min(job.total, Math.floor(((Date.now() - job.t0) / 1000) * 40));
  return { removed, left: job.total - removed, busy: removed < job.total };
}
function withOutpostJob(account) {
  const job = outpostJob(account.id);
  if (!job) return account;
  const base = { checked_at: now(), online: 3, official: 20, other: 10, empty: 0 };
  return { ...account, outposts_busy: job.busy, outposts: { ...base, total: 4210 - job.removed, gateway: 3900 - job.removed + 280, removable: job.left, removed: job.removed } };
}

function json(res, code, body, extra = {}) {
  res.writeHead(code, { "Content-Type": "application/json; charset=utf-8", "Cache-Control": "no-store", ...extra });
  res.end(JSON.stringify(body));
}
const fail = (res, code, errCode, message) => json(res, code, { error: { code: errCode, message, type: "x" } });

const sessions = new Set();
function readBody(req) {
  return new Promise((resolve) => {
    let b = "";
    req.on("data", (c) => (b += c));
    req.on("end", () => {
      try { resolve(b ? JSON.parse(b) : {}); } catch { resolve({}); }
    });
  });
}

const csvCell = (v) => {
  let s = String(v ?? "");
  if (/^[=+\-@\t\r]/.test(s)) s = "'" + s;
  return /[",\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
};

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, "http://x");
  const p = url.pathname;
  const cookie = /q2a=([^;]+)/.exec(req.headers.cookie || "")?.[1];
  const authed = cookie && sessions.has(cookie);

  if (p === "/admin/auth/login" && req.method === "POST") {
    const b = await readBody(req);
    if (b.password !== PASSWORD) return fail(res, 401, "invalid_credentials", "Invalid username or password.");
    const tok = Math.random().toString(36).slice(2);
    sessions.add(tok);
    return json(res, 200, { status: "ok", username: "root" }, { "Set-Cookie": `q2a=${tok}; Path=/admin/; HttpOnly; SameSite=Strict` });
  }
  if (p === "/admin/auth/logout") {
    sessions.delete(cookie);
    return json(res, 200, { status: "ok" }, { "Set-Cookie": "q2a=; Path=/admin/; Max-Age=0" });
  }
  if (p === "/admin/auth/me") return authed ? json(res, 200, { authenticated: true, username: "root", mode: "session" }) : fail(res, 401, "admin_auth_required", "Not signed in.");
  if (p === "/healthz") return json(res, 200, { status: "ok", version: "mock" });
  if (!p.startsWith("/admin/")) return fail(res, 404, "not_found", "no");
  if (!authed) return fail(res, 401, "admin_auth_required", "Administrator sign-in required.");

  if (p === "/admin/info") return json(res, 200, { version: "v0.9.0-mock", commit: "abc1234", request_log: true, request_log_content: "all", request_log_content_days: 3, admin_session: true, cloud_skills_auto_disable: true });

  if (p === "/admin/accounts/summary") {
    return json(res, 200, { ...summary(), active_connections: 3, active_sessions: 7, upstream: { window_sec: 300, requests: 120, server_errors: 2, throttled: 4, error_rate: 0.017, ttft_p50_ms: 1480, ttft_p95_ms: 4200, status: "ok" } });
  }
  if (p === "/admin/accounts" && req.method === "GET") {
    const rows = filtered(url.searchParams);
    if (!rows) return fail(res, 400, "invalid_request", "unknown sort");
    const size = Math.min(500, Math.max(1, Number(url.searchParams.get("page_size")) || 50));
    const page = Math.max(1, Number(url.searchParams.get("page")) || 1);
    return json(res, 200, { total: accounts.length, matched: rows.length, page, page_size: size, pages: Math.ceil(rows.length / size), items: rows.slice((page - 1) * size, page * size).map(slim), summary: summary() });
  }
  if (p === "/admin/accounts/detail") {
    const a = accounts.find((x) => x.id === url.searchParams.get("id"));
    if (!a) return fail(res, 404, "account_not_found", "Account not found.");
    const { _used, ...rest } = a;
    return json(res, 200, { account: withOutpostJob(rest) });
  }
  if (p === "/admin/accounts/export") {
    const rows = filtered(url.searchParams) || [];
    if (url.searchParams.get("format") === "json") return json(res, 200, rows.map(slim), { "Content-Disposition": 'attachment; filename="quick2api-accounts.json"' });
    const head = "email,display_name,state,region,proxy,monthly_used,monthly_limit,monthly_percent,id";
    const body = rows.map((a) => [a.email, a.display_name, a.state, a.region, a.proxy, a.quota?.monthly_used, a.quota?.monthly_limit, a.quota?.monthly_percent, a.id].map(csvCell).join(","));
    res.writeHead(200, { "Content-Type": "text/csv; charset=utf-8", "Content-Disposition": 'attachment; filename="quick2api-accounts.csv"' });
    return res.end("\uFEFF" + [head, ...body].join("\n"));
  }
  if (p === "/admin/accounts/bulk") {
    const b = await readBody(req);
    let targets;
    if (b.ids) targets = accounts.filter((a) => b.ids.includes(a.id));
    else if (b.filter) {
      const q = new URLSearchParams({ q: b.filter.q || "", state: b.filter.state || "", region: b.filter.region || "" });
      targets = filtered(q);
    } else return fail(res, 400, "invalid_request", "ids or filter is required");
    if (b.action === "clean-outposts") {
      let started = 0, busy = 0, unusable = 0;
      for (const a of targets) {
        if (a.disabled || a.state === "auth") unusable++;
        else if (outpostJob(a.id)?.busy) busy++;
        else { outpostJobs.set(a.id, { t0: Date.now(), total: 3980 }); started++; }
      }
      return json(res, 202, { status: "started", action: b.action, requested: targets.length, succeeded: started, changed: started, skipped: busy + unusable, busy, unusable, failed: [] });
    }
    await new Promise((r) => setTimeout(r, 400));
    let changed = 0;
    for (const a of targets) {
      if (b.action === "disable") { a.disabled = true; a.state = "disabled"; changed++; }
      else if (b.action === "enable") { a.disabled = false; a.state = a.cooldown_remaining_sec ? "monthly_quota" : "available"; changed++; }
      else if (b.action === "reset-cooldown" && a.cooldown_remaining_sec) { a.cooldown_remaining_sec = 0; a.cooldown_kind = ""; a.last_error = ""; a.state = "available"; changed++; }
      else if (b.action === "set-proxy") { a.proxy = b.proxy_url; changed++; }
      else if (b.action === "delete") { accounts.splice(accounts.indexOf(a), 1); changed++; }
    }
    return json(res, 200, { status: "ok", action: b.action, requested: targets.length, succeeded: targets.length, changed, skipped: 0, failed: [] });
  }
  if (p === "/admin/accounts/reset-cooldown" || p === "/admin/accounts/toggle" || p === "/admin/accounts/delete" || p === "/admin/accounts/proxy") {
    const b = await readBody(req);
    const a = accounts.find((x) => x.id === b.id);
    if (!a) return fail(res, 404, "account_not_found", "Account not found.");
    if (p.endsWith("toggle")) { a.disabled = b.disabled; a.state = b.disabled ? "disabled" : "available"; }
    if (p.endsWith("delete")) accounts.splice(accounts.indexOf(a), 1);
    if (p.endsWith("reset-cooldown")) { a.cooldown_remaining_sec = 0; a.state = "available"; }
    if (p.endsWith("proxy")) a.proxy = b.proxy_url;
    return json(res, 200, { status: "ok", changed: true, cleared: 1, deleted: b.id, account: a });
  }
  if (p === "/admin/accounts/probe-proxy") return json(res, 200, { status: "ok", egress_ip: "203.0.113.42", latency_ms: 312 });
  if (p === "/admin/accounts/cloud-skills") {
    const b = await readBody(req);
    return json(res, 200, { status: "ok", account: { ...accounts.find((x) => x.id === b.id), cloud_skills: { enabled: b.action === "disable" ? [] : ["browser", "canvas_pptx"], total: 14, checked_at: now() } } });
  }
  if (p === "/admin/accounts/outposts") {
    const b = await readBody(req);
    if (outpostJob(b.id)?.busy) return fail(res, 409, "busy", "The account's device records are being read or cleaned already.");
    const a = accounts.find((x) => x.id === b.id);
    if (!a) return fail(res, 404, "account_not_found", "Account not found.");
    outpostJobs.delete(b.id);
    a.outposts = { checked_at: now(), total: 4210, online: 3, gateway: 3900, empty: 280, official: 20, other: 10, removable: 3980, removed: 0 };
    return json(res, 200, { status: "ok", account: a });
  }
  if (p === "/admin/accounts/outposts/clean") {
    const b = await readBody(req);
    const a = accounts.find((x) => x.id === b.id);
    if (!a) return fail(res, 404, "account_not_found", "Account not found.");
    if (outpostJob(b.id)?.busy) return fail(res, 409, "busy", "The account's device records are being read or cleaned already.");
    outpostJobs.set(b.id, { t0: Date.now(), total: 3980 });
    return json(res, 202, { status: "started", account: withOutpostJob(a) });
  }
  if (p === "/admin/reload") return json(res, 200, { status: "ok", reload: { total: accounts.length, enabled: accounts.length - 2 } });
  if (p === "/admin/metrics") return json(res, 200, metrics());
  if (p === "/admin/metrics/reset") return json(res, 200, { status: "ok" });
  if (p === "/admin/logs") {
    const since = Number(url.searchParams.get("since")) || 0;
    const entries = logs.filter((l) => l.seq > since);
    return json(res, 200, { entries, latest_seq: logs.at(-1).seq, total_buffered: logs.length, tags });
  }
  if (p === "/admin/logs/clear") return json(res, 200, { status: "ok" });
  if (p === "/admin/config") {
    if (req.method === "PUT") return json(res, 200, { status: "ok", applied: ["debug"], restart: [] });
    return json(res, 200, { path: "config.yaml", hash: "h1", fields: configFields, api_keys: { keys: [{ id: "k1", masked: "sk-q2a…9f3a", limits: { usage: { day_requests: 41, requests: 1200, tokens: 9100000 } } }, { id: "k2", masked: "sk-q2a…02bc", limits: { policy: { name: "ci", models: ["quick-fast"], daily_requests: 500, total_tokens: 0, expires_at: 0 }, usage: { day_requests: 500, requests: 800, tokens: 1000 }, blocked: "daily_requests" } }] }, admin_api_keys: { keys: [{ id: "a1", masked: "adm-…77cd" }] }, admin_password: {} });
  }
  if (p === "/admin/update/check") return json(res, 200, { current: "v0.9.0-mock", current_known: true, latest: "v0.9.1", available: true, enabled: true, has_package: true, can_install: true, platform: "windows/amd64", checked_at: now(), published_at: new Date().toISOString(), notes: "Console rebuilt.\n- New account pool table", url: "https://github.com/" });
  if (p === "/admin/playground/models") return json(res, 200, { data: [{ id: "quick-smart(high)" }, { id: "quick-fast" }] });
  if (p === "/admin/requests/detail") {
    const id = url.searchParams.get("id") || "";
    const t = Date.now();
    return json(res, 200, { sid: "sess-aaaaaa", file: "2026-12-05/sess-aaaaaa.jsonl", req: id, session: { protocol: "openai", client: "claude-code/2.0" }, earlier_turns: 0, turns: [{ req: id, t, model: "quick-smart(high)", latency_ms: 6200, attempts: 1, status: "ok" }],
      events: [{ type: "turn_start", t, model: "quick-smart(high)", mode: "smart", effort: "high", stream: true, msgs: 12, tools: 18 }, { type: "message", t: t + 1, role: "user", blocks: [{ type: "text", chars: 98 }] }, { type: "message", t: t + 6100, role: "assistant", blocks: [{ type: "text", chars: 100 }, { type: "tool_use", name: "Bash", id: "toolu_01", bytes: 40 }] }, { type: "attempt", t: t + 5, n: 1, account: accounts[0].id, path: "reuse", reason: "hit", warm: true }, { type: "attempt_end", t: t + 6000, n: 1, ok: true, frames: 14 }, { type: "turn_end", t: t + 6200, status: "ok", http: 200, latency_ms: 6200, ttft_ms: 1700, attempts: 1, stop: "stop", close: "pooled", usage: { input: 2400, cache_read: 21000, cache_write: 900, output: 700 }, served_model: "claude-sonnet-4-5" }] });
  }
  if (p === "/admin/requests/search") {
    const q = (url.searchParams.get('q') || '').trim();
    if (!q) return fail(res, 400, 'missing_query', 'Query parameter q is required.');
    if (q === 'busy') return fail(res, 429, 'search_busy', 'Other searches are running; try again in a moment.');
    await new Promise((r) => setTimeout(r, 350));
    const r = search(q, url.searchParams.get('scope') || '', Number(url.searchParams.get('since')) || 0, Math.min(200, Number(url.searchParams.get('limit')) || 50));
    if (q === 'timeout') return json(res, 200, { ...r, truncated: 'timeout', scanned_files: 3, total_files: 41 });
    if (q === 'hits') return json(res, 200, { ...search('the', '', 0, 50), truncated: 'hits' });
    if (q === 'files') return json(res, 200, { ...r, truncated: 'files', scanned_files: 2000, total_files: 3150 });
    return json(res, 200, r);
  }
  if (p === "/admin/requests/content") {
    return json(res, 200, { req: url.searchParams.get('id'), mode: 'all', system: { sha: 'abc', bytes: 40, text: 'You are a careful engineer.' },
      messages: [
        { role: 'user', reply: false, partial: false, blocks: [{ type: 'text', bytes: 98, text: 'Why does the Scheduler drop jobs when the queue is full? It happens every night around 03:00.' }] },
        { role: 'assistant', reply: true, partial: false, blocks: [{ type: 'text', bytes: 100, text: 'The scheduler drops a job when its queue is full. Raise max_queue or add backpressure in submit().' }, { type: 'tool_use', name: 'Bash', bytes: 40, id: 'toolu_01', text: '{"command":"grep -rn scheduler src/"}' }] },
      ] });
  }
  if (p === "/admin/oauth/login") return json(res, 200, { login_id: "L1", phase: "login", url: "https://quick.aws.com/login?x=1", expires_in_sec: 600 });
  return fail(res, 404, "not_found", "mock has no " + p);
});

server.listen(PORT, "127.0.0.1", () => console.log(`mock admin API on http://127.0.0.1:${PORT}  password: ${PASSWORD}`));
