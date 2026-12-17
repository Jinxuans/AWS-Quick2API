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
import { Button, Empty, ErrorLine, IconButton, Meter, copyText } from "../components/ui";
import { Icon } from "../components/Icon";
import { AddAccountDialog } from "./AddAccountDialog";
import { ErrorBoundary } from "../components/ErrorBoundary";

export function Overview() {
  const { summary, summaryError, reloadSummary, refresh, toast } = useApp();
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

      {summary && (summary.total === 0 || (m && m.totals.requests === 0)) && (
        <ErrorBoundary title="新手指引">
          <FirstRun accounts={summary.total} onAdd={() => setAdding(true)} toast={toast} />
        </ErrorBoundary>
      )}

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
              <Empty title="还没有账号">
                <p>添加账号后，这里会显示各状态的账号数量和配额。</p>
                <p style={{ marginTop: 12 }}><Button size="sm" variant="primary" icon="plus" onClick={() => setAdding(true)}>添加第一个账号</Button></p>
              </Empty>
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
            <Empty title="数据不足">至少需要 1 小时的配额读数才能估算消耗速度；网关重启后这段历史从头开始，请先添加账号并发起请求，稍后再来查看。</Empty>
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
            {!m ? <div className="skeleton" style={{ height: 150 }} /> : m.by_model.length === 0 ? <Empty title="还没有模型调用">用客户端向网关发起一次请求，或去 <Link className="link" to="/playground">调试页</Link> 试一条消息。</Empty> : <ModelBars models={m.by_model} />}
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
            <Empty title="还没有模型报告">请求完成后 Quick 会报告实际服务的模型；可以先去 <Link className="link" to="/playground">调试页</Link> 发一条消息。</Empty>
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

const HINT_KEY = "q2a_firstrun_hint_dismissed";

function FirstRun({ accounts, onAdd, toast }: { accounts: number; onAdd: () => void; toast: (text: string, kind?: "ok" | "err") => void }) {
  const baseURL = `${location.origin}/v1`;
  const [hidden, setHidden] = useState(() => localStorage.getItem(HINT_KEY) === "1");
  const hasAccounts = accounts > 0;

  const copy = async () => toast((await copyText(baseURL)) ? "已复制 Base URL" : "剪贴板不可用，请手动复制", "ok");

  if (hasAccounts) {
    if (hidden) return null;
    return (
      <div className="firstrun-hint" role="note">
        <p className="firstrun-hint-text">
          <strong>账号已就绪，还没有请求。</strong> 把 <span className="mono">{baseURL}</span> 和 API 密钥填进你的客户端，发起第一次请求。
        </p>
        <Button size="sm" icon="copy" onClick={() => void copy()}>复制 Base URL</Button>
        <Link className="btn btn-primary btn-sm" to="/keys">获取 API 密钥</Link>
        <IconButton icon="x" label="不再提示" onClick={() => { localStorage.setItem(HINT_KEY, "1"); setHidden(true); }} />
      </div>
    );
  }

  return (
    <section className="card firstrun" aria-labelledby="firstrun-title">
      <div className="card-head">
        <div>
          <h2 className="card-title" id="firstrun-title">两步开始使用</h2>
          <p className="card-desc">先接入账号，再把网关地址和密钥填进你的客户端。</p>
        </div>
      </div>
      <ol className="firstrun-steps">
        <li className="firstrun-step is-next">
          <span className="firstrun-no" aria-hidden="true">1</span>
          <div className="firstrun-body">
            <div>
              <h3 className="firstrun-name">添加第一个账号</h3>
              <p className="firstrun-text">登录或导入 Amazon Quick 账号，网关用它们转发请求。</p>
            </div>
            <div className="firstrun-actions">
              <Button variant="primary" icon="plus" onClick={onAdd}>添加账号</Button>
            </div>
          </div>
        </li>
        <li className="firstrun-step">
          <span className="firstrun-no" aria-hidden="true">2</span>
          <div className="firstrun-body">
            <div>
              <h3 className="firstrun-name">复制 Base URL 与 API 密钥</h3>
              <p className="firstrun-text">在客户端里填入下面的地址，并使用你的 API 密钥。</p>
            </div>
            <div className="firstrun-url">
              <input value={baseURL} readOnly aria-label="Base URL" onFocus={(e) => e.currentTarget.select()} />
              <Button icon="copy" onClick={() => void copy()}>复制</Button>
            </div>
            <div className="firstrun-actions">
              <Link className="btn btn-secondary" to="/keys"><Icon name="key" size={15} />创建 / 查看 API 密钥</Link>
            </div>
          </div>
        </li>
      </ol>
    </section>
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
