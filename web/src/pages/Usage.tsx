import { useState } from "react";
import { api, errMessage } from "../api";
import { useApp, usePoll } from "../store";
import type { Metrics } from "../types";
import { fmtCompact, fmtDateTime, fmtDuration, fmtLatency, fmtNum, shortAccountId } from "../format";
import { Link } from "react-router-dom";
import { Button, Empty, ErrorLine, Segmented } from "../components/ui";
import { UsageByAccount, UsageReconcile } from "./UsageAccounts";

type View = "overview" | "accounts" | "reconcile";

export function Usage() {
  const { toast, confirm } = useApp();
  const metrics = usePoll((signal) => api<Metrics>("/admin/metrics", { signal }), []);
  const m = metrics.data;
  const [allAccounts, setAllAccounts] = useState(false);
  const [view, setView] = useState<View>("overview");

  const reset = async () => {
    const ok = await confirm({ title: "重置统计", body: "清空请求数、Token、模型与账号用量统计、趋势图和最近请求，并从现在重新计。不影响账号与配置。", confirmLabel: "重置", danger: true });
    if (!ok) return;
    try {
      await api("/admin/metrics/reset", { method: "POST" });
      toast("统计已重置");
      metrics.reload();
    } catch (e) {
      toast(errMessage(e), "err");
    }
  };

  if (!m) return metrics.error ? <ErrorLine onRetry={metrics.reload}>{metrics.error}</ErrorLine> : <div className="skeleton" style={{ height: 320 }} />;

  const t = m.totals;
  const accounts = allAccounts ? m.by_account : m.by_account.slice(0, 15);

  return (
    <>
      <div className="page-head">
        <p className="page-sub">自 {fmtDateTime(m.counting_since)} 起的统计（重启后保留，重置后重新计）· 本次已运行 {fmtDuration(m.uptime_sec)}</p>
        <div className="btn-row">
          <Link className="btn btn-secondary btn-md" to="/requests">查看请求记录</Link>
          <Button variant="danger-ghost" icon="trash" onClick={() => void reset()}>重置统计</Button>
        </div>
      </div>

      <section className="card statstrip" aria-label="累计">
        <Cell label="请求" value={fmtNum(t.requests)} sub={`成功率 ${t.requests ? t.success_rate_percent.toFixed(1) + "%" : "--"} · 失败 ${fmtNum(t.errors)}`} />
        <Cell label="输入 / 输出 Token" value={`${fmtCompact(t.input_tokens)} / ${fmtCompact(t.output_tokens)}`} sub={`流式 ${fmtNum(t.stream_requests)} · 带工具 ${fmtNum(t.tool_call_requests)}`} />
        <Cell label="缓存读 / 写" value={`${fmtCompact(t.cache_read_tokens)} / ${fmtCompact(t.cache_write_tokens)}`} sub={`命中率 ${t.total_tokens ? t.cache_hit_rate_percent.toFixed(1) + "%" : "--"}`} />
        <Cell label="平均耗时" value={fmtLatency(t.avg_latency_ms)} sub={t.cost_usd > 0 ? `成本 $${t.cost_usd.toFixed(4)}` : `限流 ${fmtNum(t.rate_limited)} 次`} />
      </section>
      <div className="btn-row">
        <Segmented<View>
          label="统计视图"
          value={view}
          onChange={setView}
          options={[
            { value: "overview", label: "总览" },
            { value: "accounts", label: "账号 × 模型", title: "每个账号用了哪些模型，以及模型输出的耗时" },
            { value: "reconcile", label: "配额对照", title: "Quick 的配额消耗和耗时是否对得上" },
          ]}
        />
      </div>

      {view === "overview" && (<>

      <section className="card" aria-labelledby="by-model">
        <div className="card-head"><div><h2 className="card-title" id="by-model">按模型</h2><p className="card-desc">{m.by_model.length} 个模型</p></div></div>
        {m.by_model.length === 0 ? <Empty title="暂无模型使用数据" /> : (
          <div className="table-wrap">
            <table className="data">
              <thead><tr><th>模型</th><th className="num">请求</th><th className="num">成功率</th><th className="num col-hide-md">输入</th><th className="num col-hide-md">缓存读</th><th className="num">缓存命中</th><th className="num col-hide-md">输出</th><th className="num col-hide-md">工具调用</th><th className="num">平均耗时</th><th className="num col-hide-md">成本</th></tr></thead>
              <tbody>
                {m.by_model.map((x) => (
                  <tr key={x.model}>
                    <td className="mono cell-main">{x.model}</td>
                    <td className="num mono">{fmtNum(x.requests)}</td>
                    <td className="num mono">{x.requests ? ((x.success / x.requests) * 100).toFixed(1) + "%" : "--"}</td>
                    <td className="num mono col-hide-md">{fmtCompact(x.input_tokens)}</td>
                    <td className="num mono col-hide-md cache-tok">{fmtCompact(x.cache_read_tokens)}</td>
                    <td className="num mono">{x.cache_hit_rate_percent.toFixed(1)}%</td>
                    <td className="num mono col-hide-md">{fmtCompact(x.output_tokens)}</td>
                    <td className="num mono col-hide-md">{fmtNum(x.tool_call_requests)}</td>
                    <td className="num mono">{fmtLatency(x.avg_latency_ms)}</td>
                    <td className="num mono col-hide-md">{x.cost_usd > 0 ? "$" + x.cost_usd.toFixed(4) : "--"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <section className="card" aria-labelledby="by-acct">
        <div className="card-head"><div><h2 className="card-title" id="by-acct">按账号</h2><p className="card-desc">{m.by_account.length} 个账号处理过请求，按请求数排序</p></div>
          {m.by_account.length > 15 && <Button size="sm" variant="ghost" onClick={() => setAllAccounts((v) => !v)}>{allAccounts ? "收起" : `显示全部 ${m.by_account.length} 个`}</Button>}
        </div>
        {m.by_account.length === 0 ? <Empty title="暂无账号用量" /> : (
          <div className="table-wrap">
            <table className="data">
              <thead><tr><th>账号</th><th className="num">请求</th><th className="num col-hide-md">成功</th><th className="num">失败</th><th className="num col-hide-md">限流</th><th className="num">Token</th><th className="num col-hide-md">平均耗时</th><th className="num col-hide-md">最近使用</th></tr></thead>
              <tbody>
                {accounts.map((x) => (
                  <tr key={x.account_id}>
                    <td><div className="truncate cell-main" style={{ maxWidth: 320 }} title={x.account_id}>{shortAccountId(x.account_id)}</div></td>
                    <td className="num mono">{fmtNum(x.requests)}</td>
                    <td className="num mono col-hide-md">{fmtNum(x.success)}</td>
                    <td className={`num mono${x.errors ? " t-err" : ""}`}>{fmtNum(x.errors)}</td>
                    <td className="num mono col-hide-md">{fmtNum(x.rate_limited)}</td>
                    <td className="num mono">{fmtCompact(x.total_tokens)}</td>
                    <td className="num mono col-hide-md">{fmtLatency(x.avg_latency_ms)}</td>
                    <td className="num mono col-hide-md">{fmtDateTime(x.last_used_at)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
      </>)}
      {view === "accounts" && <UsageByAccount />}
      {view === "reconcile" && <UsageReconcile />}

    </>
  );
}

function Cell({ label, value, sub }: { label: string; value: string; sub: string }) {
  return (
    <div className="stat">
      <div className="stat-label">{label}</div>
      <div className="stat-value">{value}</div>
      <div className="stat-sub">{sub}</div>
    </div>
  );
}
