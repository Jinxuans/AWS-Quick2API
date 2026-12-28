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
  alerts.push({
    id: "served_model_drift:smart", level: "warning", title: "模型路由漂移：smart",
    detail: "最近 20 轮的多数模型是 claude-opus-5-5，24 小时多数是 claude-sonnet-5-5",
    count: 20, mode: "smart", recent_model: "claude-opus-5-5", majority_model: "claude-sonnet-5-5",
  });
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
  const models = ["claude-opus-5.5", "quick-fast", "quick-smart", "claude-sonnet-4-5"];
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
    const requested = pick(models);
    return { id: `chatcmpl-${(1e12 + i * 7919).toString(36)}`, timestamp: now() - i * 41, model: requested, requested_model: requested, served_model: "claude-sonnet-4-5", account_id: a?.id, stream: rnd() < 0.8, tool_calls: rnd() < 0.4 ? 2 : 0, status: ok ? "ok" : "upstream_error", http_status: ok ? 200 : 502, latency_ms: lat, ttft_ms: Math.floor(lat * 0.3), input_tokens: 2000 + Math.floor(rnd() * 3000), output_tokens: 300 + Math.floor(rnd() * 900), cache_read_tokens: 15000 + Math.floor(rnd() * 20000), cache_write_tokens: 800, total_tokens: 20000 + Math.floor(rnd() * 20000), session_id: "sess-" + (i % 9).toString(16).repeat(6), session_new: i % 9 === 0, cached: i === 4, warm: i % 5 === 0 };
  });
  const sum = (k) => by_model.reduce((s, m) => s + m[k], 0);
  const requests = sum("requests");
  return {
    started_at: now() - 3600 * 29, counting_since: now() - 86400 * 9, uptime_sec: 3600 * 29, active_turns: 2,
    totals: { requests, success: requests - 40, errors: 40, rate_limited: 3, stream_requests: sum("stream_requests"), tool_call_requests: sum("tool_call_requests"), input_tokens: sum("input_tokens"), output_tokens: sum("output_tokens"), cache_read_tokens: sum("cache_read_tokens"), cache_write_tokens: sum("cache_write_tokens"), total_tokens: sum("total_tokens"), cache_hit_rate_percent: 83.9, success_rate_percent: ((requests - 40) / requests) * 100, avg_latency_ms: 5120, cost_usd: 0, reply_cache_hits: 12, warm_spare_hits: 233 },
    by_model, by_account, hourly, recent,
  };
}

// What each account did with each model, and how the quota compares. Derived
// from the account's position so the numbers hold still between polls.
const USE_MODELS = ["claude-opus-5.5", "quick-fast", "quick-smart", "claude-sonnet-4-5"];

function useStats(requests, errors, ttft, output) {
  const timed = Math.max(0, requests - errors);
  const latency = timed * (ttft + output) + errors * 900;
  return {
    requests, success: requests - errors, errors, rate_limited: 0,
    stream_requests: Math.floor(requests * 0.8), tool_call_requests: Math.floor(requests * 0.5),
    input_tokens: requests * 2300, output_tokens: requests * 650, cache_read_tokens: requests * 20000, cache_write_tokens: requests * 800,
    total_tokens: requests * 23750, cache_hit_rate_percent: 84.2, cost_usd: Math.round(requests * 0.0042 * 1e4) / 1e4,
    latency_ms: latency, avg_latency_ms: requests ? Math.round(latency / requests) : 0,
    timed, ttft_ms: timed * ttft, avg_ttft_ms: timed ? ttft : 0, output_ms: timed * output, avg_output_ms: timed ? output : 0,
    last_used_at: now() - requests * 7,
  };
}

function limitOf(sp) {
  const n = Number(sp.get("limit"));
  return n > 0 ? Math.min(n, 500) : 50;
}

function matchesAccount(a, sp) {
  const text = (sp.get("q") || "").toLowerCase();
  if (sp.get("account_id") && sp.get("account_id") !== a.id) return false;
  return !text || [a.email, a.display_name, a.id].some((f) => (f || "").toLowerCase().includes(text));
}

function usageAccounts(sp) {
  const live = accounts.filter((a) => a.state === "available" && matchesAccount(a, sp));
  const rows = live.map((a, i) => {
    const models = USE_MODELS.slice(0, 1 + (i % 4)).map((model, k) => {
      const requests = Math.max(3, 90 - i * 2 - k * 20 + (k === 0 ? 30 : 0));
      return { model, ...useStats(requests, (i + k) % 5 === 0 ? 2 : 0, 700 + k * 350 + (i % 7) * 40, 2800 + k * 1100 + (i % 5) * 150) };
    });
    // Every third account also has requests from before per-model records existed.
    if (i % 3 === 0) models.push({ model: "(pre-breakdown)", legacy: true, ...useStats(40 + i, 1, 0, 0), timed: 0, ttft_ms: 0, avg_ttft_ms: 0, output_ms: 0, avg_output_ms: 0, cost_usd: 0, last_used_at: 0 });
    const total = models.reduce((s, m) => {
      for (const key of ["requests", "success", "errors", "stream_requests", "tool_call_requests", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "total_tokens", "cost_usd", "latency_ms", "timed", "ttft_ms", "output_ms"]) s[key] = (s[key] || 0) + m[key];
      s.last_used_at = Math.max(s.last_used_at || 0, m.last_used_at);
      return s;
    }, { rate_limited: 0 });
    total.cost_usd = Math.round(total.cost_usd * 1e4) / 1e4;
    total.cache_hit_rate_percent = Math.round((total.cache_read_tokens / (total.input_tokens + total.cache_read_tokens + total.cache_write_tokens)) * 1000) / 10;
    total.avg_latency_ms = Math.round(total.latency_ms / total.requests);
    total.avg_ttft_ms = total.timed ? Math.round(total.ttft_ms / total.timed) : 0;
    total.avg_output_ms = total.timed ? Math.round(total.output_ms / total.timed) : 0;
    models.sort((x, y) => y.output_ms - x.output_ms);
    return { account_id: a.id, email: a.email, display_name: a.display_name, ...total, models };
  });
  const sorts = { output_ms: "output_ms", requests: "requests", tokens: "total_tokens", cost: "cost_usd", errors: "errors", avg_output_ms: "avg_output_ms" };
  const key = sorts[sp.get("sort")] || "output_ms";
  rows.sort((x, y) => y[key] - x[key]);
  const names = new Map();
  for (const r of rows) for (const m of r.models) if (!m.legacy) names.set(m.model, (names.get(m.model) || 0) + m.requests);
  return {
    counting_since: now() - 86400 * 9, breakdown_since: now() - 86400 * 3,
    total: rows.length, models: [...names].sort((x, y) => y[1] - x[1]).map(([m]) => m),
    accounts: rows.slice(0, limitOf(sp)),
  };
}

const round1 = (x) => Math.round(x * 10) / 10;
const round2 = (x) => Math.round(x * 100) / 100;

// Per-account ratios of actual to predicted monthly units. Most sit near 1,
// one runs high (1.8), one low, and a few are pinned by too few windows.
function reconRatio(i) {
  if (i === 4) return 1.8;
  if (i === 5) return 0.58;
  return 0.9 + (i % 7) * 0.03;
}

function reconMonthly(i, min) {
  const windows = (i * 5 + 2) % 8;
  const outsideOne = i === 7;
  if (windows === 0) {
    return { windows: 0, units: 0, late_units: 0, outside_windows: outsideOne ? 2 : 0, outside_units: outsideOne ? 24 : 0, attempts: 0, predicted_units: 0, ratio: 0, enough: false, models: [], recent: [] };
  }
  const ratio = reconRatio(i);
  const late = i % 4 === 1;
  const wins = Array.from({ length: windows }, (_, w) => {
    const predicted = round1(3 + ((i + w * 3) % 6) * 1.7);
    const isLate = late && w % 3 === 1;
    return {
      from: now() - (windows - w) * 5400, to: now() - (windows - w) * 5400 + 1500,
      // Quick reports whole agent minutes; the prediction is continuous.
      predicted_units: predicted, units: Math.max(1, Math.round(predicted * ratio)), attempts: 2 + ((i + w) % 5),
      model: w % 2 === 0 ? USE_MODELS[(i + w) % 2] : undefined, late: isLate || undefined,
    };
  });
  const sum = (key) => wins.reduce((s, w) => s + w[key], 0);
  const units = sum("units");
  const predicted = round1(sum("predicted_units"));
  const lateUnits = wins.filter((w) => w.late).reduce((s, w) => s + Math.min(w.units, 2), 0);
  const mainModel = USE_MODELS[i % 2];
  const single = wins.filter((w) => w.model === mainModel);
  const models = single.length
    ? [{ model: mainModel, windows: single.length, units: single.reduce((s, w) => s + w.units, 0), predicted_units: round1(single.reduce((s, w) => s + w.predicted_units, 0)), ratio: 0 }]
    : [];
  for (const m of models) m.ratio = m.predicted_units > 0 ? round2(m.units / m.predicted_units) : 0;
  return {
    windows, units, late_units: lateUnits, outside_windows: outsideOne ? 3 : 0, outside_units: outsideOne ? 24 : 0,
    attempts: wins.reduce((s, w) => s + w.attempts, 0), predicted_units: predicted, ratio: round2(units / predicted), enough: windows >= min,
    models,
    recent: wins.slice(-8).map((w) => ({ from: w.from, to: w.to, units: w.units, attempts: w.attempts, predicted_units: w.predicted_units, ...(w.model ? { model: w.model } : {}), ...(w.late ? { late: true } : {}) })),
  };
}

function reconSession(i) {
  // One account in three has less than 5 h of attempt history: its readings are not compared.
  const covered = i % 3 !== 2;
  if (!covered) {
    return { covered: false, covered_from: now() - 3600 * (1 + (i % 3)), samples: i % 6 === 2 ? 0 : 2, used_percent: 0, predicted_percent: 0, ratio: 0, recent: [] };
  }
  const count = 3 + (i % 6);
  const skew = i === 4 ? 1.35 : 0.92 + (i % 5) * 0.04;
  const recent = Array.from({ length: Math.min(count, 8) }, (_, k) => {
    // A reading is whole percent; so is the prediction (rounded down).
    const predicted = 4 + ((i * 7 + k * 5) % 23);
    return { at: now() - (count - k) * 1800, used_percent: Math.round(predicted * skew), predicted_percent: predicted };
  });
  const used = round1(recent.reduce((s, p) => s + p.used_percent, 0) / recent.length);
  const predicted = round1(recent.reduce((s, p) => s + p.predicted_percent, 0) / recent.length);
  return { covered: true, covered_from: now() - 3600 * 5 - 900 * (i % 9), samples: count, used_percent: used, predicted_percent: predicted, ratio: round2(used / predicted), last: recent[recent.length - 1], recent };
}

function spreadOf(vals) {
  const s = [...vals].sort((x, y) => x - y);
  const at = (f) => (s.length ? s[Math.min(s.length - 1, Math.floor(f * s.length))] : 0);
  return { median: at(0.5), p25: at(0.25), p75: at(0.75) };
}

function usageReconcile(sp) {
  const min = 3;
  const all = accounts.filter((a) => a.state === "available").map((a, i) => ({ account_id: a.id, email: a.email, display_name: a.display_name, monthly: reconMonthly(i, min), session: reconSession(i) }));
  const live = all.filter((a) => a.monthly.windows > 0);
  const enough = live.filter((a) => a.monthly.enough);
  const msum = (list, key) => list.reduce((s, a) => s + a.monthly[key], 0);
  // The totals cover every account; the ratio only the ones with enough windows.
  const enoughPredicted = msum(enough, "predicted_units");
  const monthly = {
    accounts: live.length, enough: enough.length, windows: msum(live, "windows"), units: msum(live, "units"), late_units: msum(live, "late_units"),
    outside_windows: msum(all, "outside_windows"), outside_units: msum(all, "outside_units"),
    predicted_units: round1(msum(live, "predicted_units")), ratio: enoughPredicted > 0 ? round2(msum(enough, "units") / enoughPredicted) : 0,
    spread: spreadOf(enough.map((a) => a.monthly.ratio)),
  };

  const withSamples = all.filter((a) => a.session.samples > 0);
  const covered = withSamples.filter((a) => a.session.covered);
  const samples = covered.reduce((s, a) => s + a.session.samples, 0);
  const weighted = (key) => (samples ? round1(covered.reduce((s, a) => s + a.session[key] * a.session.samples, 0) / samples) : 0);
  const used = weighted("used_percent");
  const pred = weighted("predicted_percent");
  const session = { accounts: withSamples.length, covered: covered.length, samples, used_percent: used, predicted_percent: pred, ratio: pred > 0 ? round2(used / pred) : 0, spread: spreadOf(covered.map((a) => a.session.ratio)) };

  const byModel = new Map();
  for (const a of enough) {
    for (const m of a.monthly.models) {
      const row = byModel.get(m.model) || { model: m.model, accounts: 0, windows: 0, units: 0, predicted_units: 0, ratio: 0 };
      row.accounts += 1; row.windows += m.windows; row.units += m.units; row.predicted_units += m.predicted_units;
      byModel.set(m.model, row);
    }
  }
  const models = [...byModel.values()].map((r) => ({ ...r, predicted_units: round1(r.predicted_units), ratio: r.predicted_units > 0 ? round2(r.units / r.predicted_units) : 0 }));

  const rows = all.filter((a) => matchesAccount(a, sp));
  const sorts = { units: (a) => a.monthly.units, ratio: (a) => a.monthly.ratio, windows: (a) => a.monthly.windows, outside: (a) => a.monthly.outside_units };
  const by = sorts[sp.get("sort")] || sorts.units;
  rows.sort((x, y) => by(y) - by(x));
  return {
    counting_since: now() - 86400 * 9, min_windows: min,
    model: {
      monthly: { first_weight: 0.75, stream_weight: 0.5, cache_read_tokens_per_sec: 160000, cache_write_tokens_per_sec: 12500, sec_per_unit: 60 },
      session: { output_sec_per_token: 0.00475, cache_read_sec_per_token: 0.0000193, cache_write_sec_per_token: 0.00013, sec_per_percent: 180, window_hours: 5 },
    },
    monthly, session, models, total: rows.length, accounts: rows.slice(0, limitOf(sp)),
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
  { key: "billing_mode", type: "string", value: "upstream", apply: "hot", in_file: true, comment: "计费方式：upstream 用上游用量，local 用网关自己数的客户端请求。" },
  { key: "proxy_url", type: "string", value: "", apply: "hot", in_file: false, comment: "全局出口代理。" },
  { key: "user_locale", type: "string", value: "zh-CN", apply: "new_sessions", in_file: true, comment: "新会话使用的语言。" },
];

const modelTiers = [{ id: "quick-fast" }, { id: "quick-balanced" }, { id: "quick-smart" }];
const defaultModelRoutes = [
  { pattern: "claude-haiku-5.5", tier: "quick-fast" },
  { pattern: "claude-sonnet-5.5", tier: "quick-balanced" },
  { pattern: "claude-opus-5.5", tier: "quick-smart" },
];
let modelRoutes = defaultModelRoutes.map((r) => ({ ...r }));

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

// Inference keys, mutable so the Keys page can generate, limit and revoke them.
const apiKeys = [
  { id: "k1", full: "sk-q2a-9f3a0c7e51d24b8aa6f1c3d2e4b5a7f9", policy: null, usage: { day_requests: 41, requests: 1200, tokens: 9100000 } },
  { id: "k2", full: "sk-q2a-02bc5d9e1a7f4c3b8e6d0a2f4c6e8b1d", policy: { name: "ci", models: ["quick-fast"], daily_requests: 500, total_tokens: 0, expires_at: 0 }, usage: { day_requests: 500, requests: 800, tokens: 1000 } },
];
const maskKey = (k) => k.slice(0, 7) + "…" + k.slice(-4);
function keyList() {
  return apiKeys.map((k) => {
    const blocked = k.policy?.daily_requests && k.usage.day_requests >= k.policy.daily_requests ? "daily_requests" : undefined;
    return { id: k.id, masked: maskKey(k.full), limits: { ...(k.policy ? { policy: k.policy } : {}), usage: k.usage, ...(blocked ? { blocked } : {}) } };
  });
}
// GET /admin/requests: the persistent request history, ~400 records over ~10 days,
// newest first, own seeded generator so the other mock data does not move. A new
// record lands every 20 s so the newest page visibly grows. The cursor names the
// last record returned ("<timestamp>:<id>"), so a page boundary stays exact when
// records are added. A page scans at most HISTORY_SCAN records, then reports
// scan_limited, like the gateway's per-request scan cap.
const HISTORY_DAYS = 14;
const HISTORY_SCAN = 150;
const history = (() => {
  let s = 20261218;
  const r = () => {
    s = (s * 1664525 + 1013904223) >>> 0;
    return s / 2 ** 32;
  };
  const models = ["claude-opus-5.5", "quick-fast", "quick-smart", "claude-sonnet-4-5"];
  const live = accounts.filter((a) => a.state === "available");
  const out = [];
  let ts = now() - 30;
  for (let i = 0; i < 400; i++) {
    const ok = r() > 0.12;
    const lat = Math.floor(2000 + r() * 9000);
    const sess = Math.floor(r() * 12);
    const requested = models[Math.floor(r() * models.length)];
    out.push({
      id: `chatcmpl-h${(1e12 + i * 104729).toString(36)}`, timestamp: ts, model: requested, requested_model: requested, served_model: "claude-sonnet-4-5",
      account_id: live[Math.floor(r() * Math.max(1, live.length))]?.id, stream: r() < 0.8, tool_calls: r() < 0.4 ? 2 : 0,
      status: ok ? "ok" : "upstream_error", http_status: ok ? 200 : 502, latency_ms: lat, ttft_ms: Math.floor(lat * 0.3),
      input_tokens: 2000 + Math.floor(r() * 3000), output_tokens: 300 + Math.floor(r() * 900), cache_read_tokens: 15000 + Math.floor(r() * 20000), cache_write_tokens: 800, total_tokens: 20000 + Math.floor(r() * 20000),
      session_id: "sess-" + sess.toString(16).repeat(6), session_new: r() < 0.08, cached: r() < 0.03, warm: r() < 0.2,
    });
    ts -= Math.floor((10 * 86400 / 400) * (0.2 + r() * 1.6));
  }
  return out;
})();
// Two requests a restart cut off: older than the first page's newest, each with a session. Their
// conversation log is not in memory (as after a restart), so the detail answers only with ?session=.
const INTERRUPTED = new Map();
for (const [pos, n] of [[3, 1], [18, 2]]) {
  const sess = "sess-" + String(n).repeat(6);
  const ts = history[pos - 1].timestamp - 20;
  const rec = {
    id: `chatcmpl-int${n}`, timestamp: ts, model: n === 1 ? "quick-smart" : "quick-fast", account_id: history[pos].account_id, stream: n === 1,
    status: "interrupted", http_status: 0, latency_ms: 41000 + n * 9000, input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, total_tokens: 0,
    session_id: sess, session_new: false,
  };
  history.splice(pos, 0, rec);
  INTERRUPTED.set(rec.id, rec);
}
let historySeq = 0;
setInterval(() => {
  const base = history[0];
  history.unshift({ ...base, id: `chatcmpl-live${(historySeq++).toString(36)}`, timestamp: now(), status: "ok", http_status: 200, cached: false });
}, 20000).unref();

function historyPage(sp) {
  const limit = Math.min(200, Math.max(1, Number(sp.get("limit")) || 50));
  const model = sp.get("model") || "";
  const status = sp.get("status") || "";
  const session = sp.get("session") || "";
  const text = (sp.get("q") || "").toLowerCase();
  let at = 0;
  const cursor = sp.get("cursor") || "";
  if (cursor) {
    const id = Buffer.from(cursor, "base64url").toString().split(":").slice(1).join(":");
    const i = history.findIndex((x) => x.id === id);
    if (i < 0) return null;
    at = i + 1;
  }
  const entries = [];
  let scanned = 0;
  let last = null;
  for (; at < history.length && entries.length < limit && scanned < HISTORY_SCAN; at++, scanned++) {
    const x = history[at];
    last = x;
    const isOk = x.status === "ok" && (x.http_status === 0 || (x.http_status >= 200 && x.http_status < 300));
    if (model && x.model !== model && x.requested_model !== model) continue;
    if (status === "interrupted") {
      if (x.status !== "interrupted") continue;
    } else if (status && (status === "ok") !== isOk) continue;
    if (session && x.session_id !== session) continue;
    if (text && ![x.id, x.account_id, x.session_id, x.model, x.requested_model, x.served_model].some((f) => (f ?? "").toLowerCase().includes(text))) continue;
    entries.push(x);
  }
  const more = at < history.length;
  const scanLimited = more && entries.length < limit;
  const next = more && last ? Buffer.from(`${last.timestamp}:${last.id}`).toString("base64url") : "";
  return { entries, next_cursor: next, retention_days: HISTORY_DAYS, scan_limited: scanLimited };
}

// GET /admin/requests/inflight: three requests that started 5 s, 47 s and 190 s before the mock
// did, so they keep ageing between polls and the oldest is past the console's 120 s warning.
// The youngest finishes 20 s after the mock started: it leaves the list and lands in the
// history as an ok row. GET /admin/mock/inflight?state=empty|many|normal switches the list.
const BOOT = Date.now();
const FLIGHT = [
  { id: "chatcmpl-run-young", age: 5, model: "quick-fast", stream: true, session_id: "sess-aaaaaa", acct: 0, finishAfter: 20 },
  { id: "chatcmpl-run-mid", age: 47, model: "quick-smart", stream: true, session_id: "sess-bbbbbb", acct: 1 },
  { id: "chatcmpl-run-stuck", age: 190, model: "quick-smart", stream: false, session_id: "sess-cccccc", acct: 2 },
];
let flightState = "normal";
let youngFinished = false;
const flightAccount = (i) => accounts.filter((a) => a.state === "available")[i]?.id ?? "";
function flightStart(f) {
  return BOOT - f.age * 1000;
}
function inflightList() {
  if (!youngFinished && Date.now() - BOOT >= 20000) {
    youngFinished = true;
    const f = FLIGHT[0];
    history.unshift({
      id: f.id, timestamp: now(), model: f.model, served_model: "claude-sonnet-4-5", account_id: flightAccount(f.acct), stream: f.stream, tool_calls: 0,
      status: "ok", http_status: 200, latency_ms: Date.now() - flightStart(f), ttft_ms: 900, input_tokens: 2100, output_tokens: 420, cache_read_tokens: 18000, cache_write_tokens: 600, total_tokens: 21120,
      session_id: f.session_id, session_new: false, cached: false, warm: false,
    });
  }
  let list = FLIGHT.filter((f) => !(f.finishAfter && youngFinished)).map((f) => ({ id: f.id, started: flightStart(f), model: f.model, account_id: flightAccount(f.acct), stream: f.stream, session_id: f.session_id }));
  if (flightState === "empty") list = [];
  if (flightState === "many") {
    for (let i = 0; i < 14; i++) list.push({ id: `chatcmpl-many-${i}`, started: Date.now() - (60 - i * 3) * 1000, model: "quick-fast", account_id: flightAccount(i % 3), stream: i % 2 === 0, session_id: i % 4 === 0 ? "" : `sess-${(i % 5).toString(16).repeat(6)}` });
  }
  list.sort((a, b) => a.started - b.started);
  const at = Date.now();
  return {
    in_flight: list.slice(0, 200).map((x) => ({ id: x.id, started_at: Math.floor(x.started / 1000), elapsed_ms: at - x.started, model: x.model, account_id: x.account_id, stream: x.stream, session_id: x.session_id })),
    total: list.length,
    server_time: at,
  };
}
// The detail of a request the log does not hold in memory: an in-flight one (no turn_end yet) or an interrupted one.
function liveDetail(id, session) {
  const run = FLIGHT.find((f) => f.id === id && !(f.finishAfter && youngFinished)) ?? (id.startsWith("chatcmpl-many-") ? { id, model: "quick-fast", stream: true, session_id: "sess-aaaaaa", age: 20 } : null);
  const cut = INTERRUPTED.get(id);
  const rec = run ?? cut;
  if (!rec) return null;
  if (cut && session !== cut.session_id) return undefined; // after a restart the index is empty: only the session file can answer
  const sid = rec.session_id;
  const t0 = cut ? cut.timestamp * 1000 - cut.latency_ms : (run.started ?? flightStart(run));
  const acct = cut ? cut.account_id : flightAccount(run.acct ?? 0);
  const events = [
    { type: "turn_start", t: t0, model: rec.requested_model || rec.model, mode: "smart", effort: "high", stream: rec.stream, msgs: 9, tools: 14 },
    { type: "message", t: t0 + 1, role: "user", blocks: [{ type: "text", chars: 240 }] },
    { type: "attempt", t: t0 + 6, n: 1, account: acct, path: "reuse", reason: "hit" },
  ];
  const turn = { req: id, t: t0, model: rec.model };
  if (cut) {
    events.push({ type: "turn_end", t: cut.timestamp * 1000, status: "interrupted", http: 0, latency_ms: cut.latency_ms, attempts: 1, error: { code: "interrupted", msg: "the gateway stopped before the reply finished" } });
    Object.assign(turn, { latency_ms: cut.latency_ms, attempts: 1, status: "interrupted" });
  }
  return { sid, file: `2026-12-18/${sid}.jsonl`, req: id, session: { protocol: "openai", client: "claude-code/2.0" }, earlier_turns: 0, turns: [turn], events };
}

// Prompt inspector mock: the same shape as GET/PUT /admin/prompts.
const promptItems = [
  {
    id: "client_presentation", category: "editable", max_len: 4000, customized: false, has_default_update: false,
    text: "# Client interface\nThis conversation is displayed by a text/API client, not the desktop app UI. Use ordinary text or Markdown.\nReply language: reply in the language of the latest message the user wrote themselves.",
    default: "# Client interface\nThis conversation is displayed by a text/API client, not the desktop app UI. Use ordinary text or Markdown.\nReply language: reply in the language of the latest message the user wrote themselves.",
  },
  {
    id: "extra_note", category: "editable", max_len: 1000, customized: false, has_default_update: false,
    text: "", default: "",
  },
  {
    id: "staging_directive", category: "editable", max_len: 2000, customized: false, has_default_update: false,
    text: "[Direct API Mode] Do NOT invoke any AWS Quick built-in tools. Acknowledge each incoming part briefly with 'OK' and wait for the final part.",
    default: "[Direct API Mode] Do NOT invoke any AWS Quick built-in tools. Acknowledge each incoming part briefly with 'OK' and wait for the final part.",
  },
  {
    id: "staging_fallback", category: "editable", max_len: 2000, customized: true, has_default_update: true,
    text: "[Direct API Mode] Use the reference notes and context from earlier parts. Do NOT invoke any built-in AWS Quick workspace tools.",
    default: "[Direct API Mode] Use the reference notes and context from earlier parts of this conversation. Do NOT invoke any built-in AWS Quick workspace, file, code, browser, memory, search, or connector tools.",
  },
  {
    id: "staging_compact", category: "editable", max_len: 2000, customized: false, has_default_update: false,
    text: "[Direct API Mode] Use the reference notes and registered client tools from earlier parts of this conversation. Never invoke Quick's built-in workspace tools.",
    default: "[Direct API Mode] Use the reference notes and registered client tools from earlier parts of this conversation. Never invoke Quick's built-in workspace tools.",
  },
  {
    id: "tool_routing", category: "protocol", max_len: 0, customized: false, has_default_update: false,
    text: "# Client tool routing\nThis request's client executes its own tools on device outpost-demo (device-demo). Use these registered tools for client actions and return their results to the user. Tool name mapping:\n- read_file: mcp__client_tools__device-demo__read_file (wire name mcp__client_tools__read_file)\n- bash: mcp__client_tools__device-demo__bash (wire name mcp__client_tools__bash)\n\nDescription of read_file (mcp__client_tools__device-demo__read_file), continued from its tool definition:\n<the rest of an over-long description>",
    default: "",
  },
  {
    id: "tool_choice", category: "protocol", max_len: 0, customized: false, has_default_update: false,
    text: "[Tool Choice = REQUIRED] You MUST call at least one of the declared caller tools in this turn.\n\n[Tool Choice = FORCED] You MUST call the declared tool named \"get_weather\" in this turn.",
    default: "",
  },
  {
    id: "output_format", category: "protocol", max_len: 0, customized: false, has_default_update: false,
    text: "[Output Format] Respond with a single valid JSON object only, with no surrounding markdown code fences or extra commentary.\n\n[Output Format] Respond with a single valid JSON value strictly conforming to this JSON Schema:\n{\"type\":\"object\"}",
    default: "",
  },
  {
    id: "staging_headers", category: "protocol", max_len: 0, customized: false, has_default_update: false,
    text: "Part 1 of 3 (reference notes). Please reply with 'OK' and wait for the next part.\n\n<reference notes body>\n\nPart 3 of 3 (final part). Please respond now based on all parts above.\n\n<final part body>",
    default: "",
  },
  {
    id: "reminder", category: "protocol", max_len: 0, customized: false, has_default_update: false,
    text: "[Client system note]\nA system or developer message that arrives in the middle of a conversation.",
    default: "",
  },
  {
    id: "placeholders", category: "protocol", max_len: 0, customized: false, has_default_update: false,
    text: "ImageEarlier: [image attached earlier in this conversation]\nContinue: Continue.\nUnreadableImage: [unreadable image omitted]\nNonTextToolOutput: [non-text tool output omitted]",
    default: "",
  },
  {
    id: "notes", category: "protocol", max_len: 0, customized: false, has_default_update: false,
    text: "[client user update]\nPlease also check the tests.\n[/client user update]\n\n[Summary of the earlier conversation]\nSummary of the earlier conversation.",
    default: "",
  },
].map((item) => ({ ...item, bytes: Buffer.byteLength(item.text) }));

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

  if (p === "/admin/status") {
    // Demo data for the overview's capacity and served-model cards (StatusInfo in web/src/types.ts).
    return json(res, 200, {
      status: "ok", version: "v1.10.3", commit: "abc1234",
      active_connections: 3, active_sessions: 7,
      request_log: true, request_log_content: "all", request_log_content_days: 3, admin_session: true,
      upstream: { window_sec: 300, requests: 120, server_errors: 2, throttled: 4, error_rate: 0.017, ttft_p50_ms: 1480, ttft_p95_ms: 4200, status: "ok" },
      served_models: {
        modes: [
          { mode: "fast", total: 412, majority: "claude-haiku-5-5", models: { "claude-haiku-5-5": 398, "claude-sonnet-5-5": 14 } },
          { mode: "balanced", total: 11072, majority: "claude-sonnet-5-5", models: { "claude-sonnet-5-5": 7041, "claude-sonnet-5": 4031 } },
          { mode: "smart", total: 16931, majority: "claude-sonnet-5-5", models: { "claude-sonnet-5-5": 9015, "claude-opus-5-5": 7916 } },
        ],
        accounts: [
          ...accounts.slice(0, 2).map((a) => ({ account_id: a.id, mode: "fast", model: "claude-sonnet-5-5" })),
          ...accounts.slice(2, 10).map((a) => ({ account_id: a.id, mode: "balanced", model: "claude-sonnet-5" })),
          ...accounts.slice(10, 19).map((a) => ({ account_id: a.id, mode: "smart", model: "claude-opus-5-5" })),
        ],
      },
      capacity: {
        monthly_units_left: 18420, burn_per_hour: 236.5, burn_window_hours: 6, runway_hours: 77.9,
        next_reset_at: now() + 9 * 86400, next_reset_units: 52000, accounts_without_reading: 3,
      },
    });
  }
  if (p === "/admin/info") return json(res, 200, { version: "v1.10.3", commit: "abc1234", request_log: true, request_log_content: "all", request_log_content_days: 3, admin_session: true });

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
  if (p === "/admin/usage/accounts") return json(res, 200, usageAccounts(url.searchParams));
  if (p === "/admin/usage/reconcile") return json(res, 200, usageReconcile(url.searchParams));
  if (p === "/admin/logs") {
    const since = Number(url.searchParams.get("since")) || 0;
    const entries = logs.filter((l) => l.seq > since);
    return json(res, 200, { entries, latest_seq: logs.at(-1).seq, total_buffered: logs.length, tags });
  }
  if (p === "/admin/logs/clear") return json(res, 200, { status: "ok" });
  if (p === "/admin/prompts") {
    if (req.method === "PUT") {
      const b = await readBody(req);
      for (const [id, raw] of Object.entries(b.overrides || {})) {
        const item = promptItems.find((x) => x.id === id);
        if (!item || item.category !== "editable") return fail(res, 400, "invalid_request", "not an editable prompt: " + id);
        const text = String(raw).trim();
        if (text && text !== item.default) {
          item.text = text;
          item.customized = true;
          item.has_default_update = false;
        } else {
          item.text = item.default;
          item.customized = false;
          item.has_default_update = false;
        }
        item.bytes = Buffer.byteLength(item.text);
      }
      for (const id of b.acknowledge || []) {
        const item = promptItems.find((x) => x.id === id);
        if (item) item.has_default_update = false;
      }
    }
    return json(res, 200, { items: promptItems });
  }
  if (p === "/admin/config") {
    if (req.method === "PUT") return json(res, 200, { status: "ok", applied: ["debug"], restart: [] });
    return json(res, 200, { path: "config.yaml", hash: "h1", fields: configFields, retired: [{ key: "warm_spare_sec", note: "备用连接总是开启，闲置 5 分钟关闭。" }], api_keys: { keys: keyList() }, admin_api_keys: { keys: [{ id: "a1", masked: "adm-…77cd" }] }, admin_password: {}, model_routes: modelRoutes });
  }
  if (p === "/admin/config/model-routes") {
    if (req.method === "PUT") {
      const b = await readBody(req);
      modelRoutes = (b.routes || []).map((r) => ({ ...r }));
      return json(res, 200, { hash: "h" + Math.floor(Math.random() * 1e6), applied: ["model_routes"], restart: [] });
    }
    return json(res, 200, { routes: modelRoutes, defaults: defaultModelRoutes, tiers: modelTiers });
  }
  if (p === "/admin/config/keys" && req.method === "POST") {
    const b = await readBody(req);
    if (b.kind === "api_keys") {
      if (b.action === "create") {
        const id = "k" + (Math.max(0, ...apiKeys.map((k) => Number(k.id.slice(1)) || 0)) + 1);
        const full = "sk-q2a-" + [...Array(32)].map(() => Math.floor(Math.random() * 16).toString(16)).join("");
        apiKeys.push({ id, full, policy: null, usage: { day_requests: 0, requests: 0, tokens: 0 } });
        return json(res, 200, { status: "ok", key: full, id });
      }
      if (b.action === "revoke") {
        const i = apiKeys.findIndex((k) => k.id === b.id);
        if (i < 0) return fail(res, 404, "key_not_found", "No such key.");
        if (apiKeys.length === 1) return fail(res, 400, "last_key", "Keep at least one key.");
        apiKeys.splice(i, 1);
        return json(res, 200, { status: "ok" });
      }
    }
    return json(res, 200, { status: "ok" });
  }
  if (p === "/admin/config/key-policy" && req.method === "POST") {
    const b = await readBody(req);
    const k = apiKeys.find((x) => x.id === b.id);
    if (!k) return fail(res, 404, "key_not_found", "No such key.");
    if (b.action === "set") k.policy = b.policy;
    else if (b.action === "clear") k.policy = null;
    else if (b.action === "reset_usage") k.usage = { day_requests: 0, requests: 0, tokens: 0 };
    return json(res, 200, { status: "ok" });
  }
  if (p === "/admin/keys/copy" && req.method === "POST") {
    const b = await readBody(req);
    const k = apiKeys.find((x) => x.id === b.id);
    return k ? json(res, 200, { key: k.full }) : fail(res, 404, "key_not_found", "no such key");
  }
  if (/^\/admin\/keys\/[^/]+\/usage\.csv$/.test(p)) {
    res.writeHead(200, { "Content-Type": "text/csv" });
    return res.end("day,model,requests,tokens\n2026-12-16,quick-fast,12,3400\n2026-12-17,quick-smart,29,98000\n");
  }
  if (p === "/admin/update/check") return json(res, 200, { current: "v1.10.3", current_known: true, latest: "v1.10.3", available: false, has_package: true, can_install: true, platform: "windows/amd64", checked_at: now(), published_at: new Date().toISOString(), notes: "Console rebuilt.\n- New account pool table", url: "https://github.com/" });
  if (p === "/admin/config/retired") return json(res, 200, { hash: "h2", applied: [], restart: [] });
  if (p === "/admin/playground/models") return json(res, 200, { data: [{ id: "quick-fast", max_reasoning_effort: "high" }, { id: "quick-balanced", max_reasoning_effort: "high" }, { id: "quick-smart", max_reasoning_effort: "max" }] });
  if (p === "/admin/requests") {
    if (req.method !== "GET") return fail(res, 405, "method_not_allowed", "GET only.");
    const page = historyPage(url.searchParams);
    if (!page) return fail(res, 400, "invalid_cursor", "Invalid cursor.");
    await new Promise((r) => setTimeout(r, 120));
    return json(res, 200, page);
  }
  if (p === "/admin/requests/inflight") {
    if (req.method !== "GET") return fail(res, 405, "method_not_allowed", "GET only.");
    return json(res, 200, inflightList(), { "Cache-Control": "no-store" });
  }
  if (p === "/admin/mock/inflight") {
    flightState = url.searchParams.get("state") || "normal";
    return json(res, 200, { state: flightState });
  }
  if (p === "/admin/requests/detail") {
    const id = url.searchParams.get("id") || "";
    const session = url.searchParams.get("session") || "";
    if (session && !/^[A-Za-z0-9_-]{1,64}$/.test(session)) return fail(res, 400, "invalid_session", "Invalid session id.");
    const live = liveDetail(id, session);
    if (live === undefined) return fail(res, 404, "request_not_found", "Request not found in the log.");
    if (live) return json(res, 200, live);
    const t = Date.now();
    return json(res, 200, { sid: "sess-aaaaaa", file: "2026-12-05/sess-aaaaaa.jsonl", req: id, session: { protocol: "openai", client: "claude-code/2.0" }, earlier_turns: 0, turns: [{ req: id, t, model: "quick-smart", latency_ms: 6200, attempts: 1, status: "ok" }],
      events: [{ type: "turn_start", t, model: "quick-smart", mode: "smart", effort: "high", stream: true, msgs: 12, tools: 18 }, { type: "message", t: t + 1, role: "user", blocks: [{ type: "text", chars: 98 }] }, { type: "message", t: t + 6100, role: "assistant", blocks: [{ type: "text", chars: 100 }, { type: "tool_use", name: "Bash", id: "toolu_01", bytes: 40 }] }, { type: "attempt", t: t + 5, n: 1, account: accounts[0].id, path: "reuse", reason: "hit", warm: true }, { type: "attempt_end", t: t + 6000, n: 1, ok: true, frames: 14 }, { type: "turn_end", t: t + 6200, status: "ok", http: 200, latency_ms: 6200, ttft_ms: 1700, attempts: 1, stop: "stop", close: "pooled", usage: { input: 2400, cache_read: 21000, cache_write: 900, output: 700 }, served_model: "claude-sonnet-4-5" }] });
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
