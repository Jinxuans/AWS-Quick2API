import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { api } from "../api";
import { usePoll, useApp } from "../store";
import type { AccountState, Metrics, StatusInfo } from "../types";
import { fmtCompact, fmtDateTime, fmtDuration, fmtFullDateTime, fmtLatency, fmtNum, pct } from "../format";
import { Alerts } from "../components/Alerts";
import { PoolBar } from "../components/PoolBar";
import { HourlyChart } from "../components/HourlyChart";
import { RequestsTable } from "../components/RequestsTable";
import { Button, Empty, ErrorLine, Meter } from "../components/ui";
import { AddAccountDialog } from "./AddAccountDialog";
import { ErrorBoundary } from "../components/ErrorBoundary";

export function Overview() {
  const { summary, summaryError, reloadSummary, refresh } = useApp();
  const nav = useNavigate();
  const [adding, setAdding] = useState(false);
  const metrics = usePoll((signal) => api<Metrics>("/admin/metrics", { signal }), []);
  const m = metrics.data;
  const status = usePoll((signal) => api<StatusInfo>("/admin/status", { signal }), []);
  const served = status.data?.served_models;
  const servedModes = served?.modes ?? [];
  const servedAccounts = served?.accounts ?? [];
  const capacity = status.data?.capacity;

  const filterAccounts = (s: AccountState) => nav(`/accounts?state=${s}`);

  const live = summary ? summary.total - summary.states.disabled : 0;
  const quotaPct = summary ? pct(summary.quota.monthly_used, summary.quota.monthly_limit) : 0;

  return (
    <>
      <div className="page-head">
        <p className="page-sub">
          {m ? `自 ${fmtDateTime(m.counting_since)} 起的统计 · 本次已运行 ${fmtDuration(m.uptime_sec)}` : "\u00a0"}
        </p>
        <Button variant="primary" icon="plus" onClick={() => setAdding(true)}>添加账号</Button>
      </div>

      {summaryError && !summary && <ErrorLine onRetry={reloadSummary}>无法读取账号池：{summaryError}</ErrorLine>}
      {summary && <ErrorBoundary title="账号池提醒"><Alerts alerts={summary.alerts} onShow={filterAccounts} /></ErrorBoundary>}

      <ErrorBoundary title="账号池">
      <section className="card" aria-labelledby="pool-title">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="pool-title">账号池</h2>
            <p className="card-desc">
              {summary ? `${fmtNum(summary.total)} 个账号 · ${fmtNum(summary.states.available)} 个可接收请求` : "读取中…"}
            </p>
          </div>
          <Link className="btn btn-ghost btn-sm" to="/accounts">管理账号</Link>
        </div>
        <div className="card-body">
          {summary ? (
            summary.total === 0 ? (
              <Empty title="还没有账号">点击右上角「添加账号」，登录或导入第一个 Amazon Quick 账号。</Empty>
            ) : (
              <>
                <PoolBar summary={summary} onToggle={filterAccounts} />
                <dl className="facts">
                  <div>
                    <dt>池内月度配额</dt>
                    <dd>
                      <span className="mono">{fmtCompact(summary.quota.monthly_used)} / {fmtCompact(summary.quota.monthly_limit)}</span>
                      <Meter value={quotaPct} label="池内月度配额已用" />
                    </dd>
                  </div>
                  <div>
                    <dt>下次配额重置</dt>
                    <dd className="mono">{summary.next_reset_at ? fmtFullDateTime(summary.next_reset_at) : "--"}</dd>
                  </div>
                  <div>
                    <dt>会话连接</dt>
                    <dd className="mono">{fmtNum(summary.active_connections)} 连接 · {fmtNum(summary.active_sessions)} 会话</dd>
                  </div>
                  <div>
                    <dt>启用中的账号</dt>
                    <dd className="mono">{fmtNum(live)}</dd>
                  </div>
                </dl>
              </>
            )
          ) : (
            <div className="skeleton" style={{ height: 76 }} />
          )}
        </div>
      </section>
      </ErrorBoundary>

      <ErrorBoundary title="关键指标">
      <section className="card statstrip" aria-label="关键指标">
        {m ? (
          <>
            <Stat label="累计请求" value={fmtNum(m.totals.requests)} sub={`成功率 ${m.totals.requests ? m.totals.success_rate_percent.toFixed(1) + "%" : "--"} · 进行中 ${m.active_turns}${m.totals.errors ? ` · 失败 ${fmtNum(m.totals.errors)}` : ""}`} />
            <Stat label="Token" value={fmtCompact(m.totals.total_tokens)} sub={`缓存命中 ${m.totals.total_tokens ? m.totals.cache_hit_rate_percent.toFixed(1) + "%" : "--"} · 输出 ${fmtCompact(m.totals.output_tokens)}`} />
            <Stat label="平均延迟" value={fmtLatency(m.totals.avg_latency_ms)} sub={summary?.upstream?.ttft_p50_ms ? `近 5 分钟首字 P50 ${fmtLatency(summary.upstream.ttft_p50_ms)}` : "近 5 分钟无请求"} />
            <Stat label="回复缓存 / 热连接" value={`${fmtNum(m.totals.reply_cache_hits)} / ${fmtNum(m.totals.warm_spare_hits)}`} sub="命中次数，未命中则走正常会话" />
          </>
        ) : (
          [0, 1, 2, 3].map((i) => <div key={i} className="stat"><div className="skeleton" style={{ height: 44 }} /></div>)
        )}
      </section>
      </ErrorBoundary>

      <ErrorBoundary title="额度跑道">
      <section className="card" aria-labelledby="capacity-title">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="capacity-title">额度跑道</h2>
            <p className="card-desc">
              按最近 {capacity ? capacity.burn_window_hours.toFixed(1) : "--"} 小时的月度用量估算，剩余额度还能用多久
            </p>
          </div>
        </div>
        <div className="card-body">
          {!capacity ? (
            <div className="skeleton" style={{ height: 76 }} />
          ) : capacity.burn_window_hours < 1 ? (
            <Empty title="数据不足">至少需要 1 小时的配额读数才能估算消耗速度；网关重启后这段历史从头开始。</Empty>
          ) : (
            <dl className="facts">
              <div>
                <dt>剩余月度额度</dt>
                <dd className="mono">{fmtNum(capacity.monthly_units_left)}</dd>
              </div>
              <div>
                <dt>每小时消耗</dt>
                <dd className="mono">{fmtNum(Math.round(capacity.burn_per_hour))}</dd>
              </div>
              <div>
                <dt>预计耗尽</dt>
                <dd className="mono">
                  {capacity.runway_hours == null
                    ? "暂无消耗"
                    : fmtFullDateTime(Date.now() / 1000 + capacity.runway_hours * 3600)}
                </dd>
              </div>
              <div>
                <dt>下次额度恢复</dt>
                <dd className="mono">
                  {capacity.next_reset_at
                    ? `${fmtFullDateTime(capacity.next_reset_at)} · +${fmtNum(capacity.next_reset_units)}`
                    : "--"}
                </dd>
              </div>
            </dl>
          )}
          {capacity && capacity.accounts_without_reading > 0 && (
            <p className="card-desc">{fmtNum(capacity.accounts_without_reading)} 个账号还没有配额读数，未计入剩余额度。</p>
          )}
        </div>
      </section>
      </ErrorBoundary>

      <div className="split">
        <ErrorBoundary title="请求曲线">{m ? <HourlyChart data={m.hourly} /> : <div className="card"><div className="skeleton" style={{ height: 260, margin: 16 }} /></div>}</ErrorBoundary>
        <ErrorBoundary title="模型分布">
        <section className="card" aria-labelledby="models-title">
          <div className="card-head">
            <div>
              <h2 className="card-title" id="models-title">模型分布</h2>
              <p className="card-desc">按调用次数</p>
            </div>
            <Link className="btn btn-ghost btn-sm" to="/usage">全部统计</Link>
          </div>
          <div className="card-body">
            {!m ? <div className="skeleton" style={{ height: 150 }} /> : m.by_model.length === 0 ? <Empty title="还没有模型调用" /> : <ModelBars models={m.by_model} />}
          </div>
        </section>
        </ErrorBoundary>
      </div>

      <ErrorBoundary title="最近请求">
      <section className="card" aria-labelledby="recent-title">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="recent-title">最近请求</h2>
            <p className="card-desc">只记录元信息，点击一行查看处理过程</p>
          </div>
          <Link className="btn btn-ghost btn-sm" to="/requests">全部请求</Link>
        </div>
        {metrics.error && !m && <div className="card-body"><ErrorLine onRetry={metrics.reload}>{metrics.error}</ErrorLine></div>}
        {m && <RequestsTable rows={m.recent} limit={10} />}
      </section>
      </ErrorBoundary>

      <ErrorBoundary title="实际服务模型">
      <section className="card" aria-labelledby="served-title">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="served-title">实际服务模型</h2>
            <p className="card-desc">近 24 小时各档位实际由哪个模型服务 · 与多数不一致的账号排在最前</p>
          </div>
        </div>
        <div className="card-body">
          {!served ? (
            <div className="skeleton" style={{ height: 90 }} />
          ) : servedModes.length === 0 ? (
            <Empty title="还没有模型报告">请求完成后 Quick 会报告实际服务的模型。</Empty>
          ) : (
            <div className="table-wrap">
              <table className="data" aria-label="各档位实际服务的模型">
                <thead>
                  <tr><th>档位</th><th>24 小时多数</th><th>模型分布</th><th>与多数不一致的账号</th></tr>
                </thead>
                <tbody>
                  {servedModes.map((mode) => {
                    const drift = servedAccounts.filter((a) => a.mode === mode.mode && a.model !== mode.majority);
                    const models = Object.entries(mode.models).sort((a, b) => b[1] - a[1]);
                    return (
                      <tr key={mode.mode}>
                        <td className="mono">{mode.mode}</td>
                        <td className="mono">{mode.majority || "--"}</td>
                        <td className="mono">{models.map(([name, n]) => `${name} ×${fmtNum(n)}`).join(" · ")}</td>
                        <td className="mono">{drift.length ? drift.map((a) => `${a.account_id} (${a.model})`).join(", ") : "—"}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </section>
      </ErrorBoundary>

      <AddAccountDialog open={adding} onClose={() => setAdding(false)} onDone={() => { reloadSummary(); refresh(); }} />
    </>
  );
}

function Stat({ label, value, sub }: { label: string; value: string; sub: string }) {
  return (
    <div className="stat">
      <div className="stat-label">{label}</div>
      <div className="stat-value">{value}</div>
      <div className="stat-sub">{sub}</div>
    </div>
  );
}

function ModelBars({ models }: { models: Metrics["by_model"] }) {
  const max = Math.max(1, ...models.map((x) => x.requests));
  const total = models.reduce((s, x) => s + x.requests, 0) || 1;
  return (
    <ul className="bars">
      {models.slice(0, 6).map((x) => (
        <li key={x.model}>
          <div className="bars-head">
            <span className="mono truncate" title={x.model}>{x.model}</span>
            <span className="t-muted mono">{fmtNum(x.requests)} 次 · {Math.round((x.requests / total) * 100)}%</span>
          </div>
          <div className="meter"><div className="meter-fill meter-ok" style={{ width: `${Math.max(3, (x.requests / max) * 100)}%` }} /></div>
        </li>
      ))}
    </ul>
  );
}
