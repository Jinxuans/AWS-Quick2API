import { useState } from "react";
import { api, errMessage } from "../api";
import { useApp, usePoll } from "../store";
import type { Metrics } from "../types";
import { fmtCompact, fmtDateTime, fmtDuration, fmtLatency, fmtNum, shortAccountId } from "../format";
import { Link } from "react-router-dom";
import { t } from "../i18n";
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
    const ok = await confirm({ title: t("重置统计"), body: t("清空请求数、Token、模型与账号用量统计、趋势图和最近请求，并从现在重新计。不影响账号与配置。"), confirmLabel: t("重置"), danger: true });
    if (!ok) return;
    try {
      await api("/admin/metrics/reset", { method: "POST" });
      toast(t("统计已重置"));
      metrics.reload();
    } catch (e) {
      toast(errMessage(e), "err");
    }
  };

  if (!m) return metrics.error ? <ErrorLine onRetry={metrics.reload}>{metrics.error}</ErrorLine> : <div className="skeleton" style={{ height: 320 }} />;

  const tot = m.totals;
  const accounts = allAccounts ? m.by_account : m.by_account.slice(0, 15);

  return (
    <>
      <div className="page-head">
        <p className="page-sub">{t("自 {since} 起的统计（重启后保留，重置后重新计）· 本次已运行 {uptime}", { since: fmtDateTime(m.counting_since), uptime: fmtDuration(m.uptime_sec) })}</p>
        <div className="btn-row">
          <Link className="btn btn-secondary btn-md" to="/requests">{t("查看请求记录")}</Link>
          <Button variant="danger-ghost" icon="trash" onClick={() => void reset()}>{t("重置统计")}</Button>
        </div>
      </div>

      <section className="card statstrip" aria-label={t("累计")}>
        <Cell label={t("请求")} value={fmtNum(tot.requests)} sub={t("成功率 {rate} · 失败 {n}", { rate: tot.requests ? tot.success_rate_percent.toFixed(1) + "%" : "--", n: fmtNum(tot.errors) })} />
        <Cell label={t("输入 / 输出 Token")} value={`${fmtCompact(tot.input_tokens)} / ${fmtCompact(tot.output_tokens)}`} sub={t("流式 {stream} · 带工具 {tools}", { stream: fmtNum(tot.stream_requests), tools: fmtNum(tot.tool_call_requests) })} />
        <Cell label={t("缓存读 / 写")} value={`${fmtCompact(tot.cache_read_tokens)} / ${fmtCompact(tot.cache_write_tokens)}`} sub={t("命中率 {rate}", { rate: tot.total_tokens ? tot.cache_hit_rate_percent.toFixed(1) + "%" : "--" })} />
        <Cell label={t("平均耗时")} value={fmtLatency(tot.avg_latency_ms)} sub={tot.cost_usd > 0 ? t("成本 {cost}", { cost: "$" + tot.cost_usd.toFixed(4) }) : t("限流 {n} 次", { n: fmtNum(tot.rate_limited) })} />
      </section>
      <div className="btn-row">
        <Segmented<View>
          label={t("统计视图")}
          value={view}
          onChange={setView}
          options={[
            { value: "overview", label: t("总览") },
            { value: "accounts", label: t("账号 × 模型"), title: t("每个账号用了哪些模型，以及模型输出的耗时") },
            { value: "reconcile", label: t("配额对照"), title: t("Quick 的配额用量和公式预测是否对得上") },
          ]}
        />
      </div>

      {view === "overview" && (<>

      <section className="card" aria-labelledby="by-model">
        <div className="card-head"><div><h2 className="card-title" id="by-model">{t("按模型")}</h2><p className="card-desc">{m.by_model.length === 1 ? t("1 个模型") : t("{n} 个模型", { n: m.by_model.length })}</p></div></div>
        {m.by_model.length === 0 ? <Empty title={t("暂无模型使用数据")} /> : (
          <div className="table-wrap">
            <table className="data">
              <thead><tr><th>{t("模型")}</th><th className="num">{t("请求")}</th><th className="num">{t("成功率")}</th><th className="num col-hide-md">{t("输入")}</th><th className="num col-hide-md">{t("缓存读")}</th><th className="num">{t("缓存命中")}</th><th className="num col-hide-md">{t("输出")}</th><th className="num col-hide-md">{t("工具调用次数")}</th><th className="num">{t("平均耗时")}</th><th className="num col-hide-md">{t("成本")}</th></tr></thead>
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
        <div className="card-head"><div><h2 className="card-title" id="by-acct">{t("按账号")}</h2><p className="card-desc">{m.by_account.length === 1 ? t("1 个账号处理过请求，按请求数排序") : t("{n} 个账号处理过请求，按请求数排序", { n: m.by_account.length })}</p></div>
          {m.by_account.length > 15 && <Button size="sm" variant="ghost" onClick={() => setAllAccounts((v) => !v)}>{allAccounts ? t("收起") : t("显示全部 {n} 个", { n: m.by_account.length })}</Button>}
        </div>
        {m.by_account.length === 0 ? <Empty title={t("暂无账号用量")} /> : (
          <div className="table-wrap">
            <table className="data">
              <thead><tr><th>{t("账号")}</th><th className="num">{t("请求")}</th><th className="num col-hide-md">{t("成功")}</th><th className="num">{t("失败")}</th><th className="num col-hide-md">{t("限流")}</th><th className="num">Token</th><th className="num col-hide-md">{t("平均耗时")}</th><th className="num col-hide-md">{t("最近使用")}</th></tr></thead>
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
