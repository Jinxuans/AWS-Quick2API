import { Fragment, useState } from "react";
import { api } from "../api";
import { usePoll } from "../store";
import type { AccountUseResponse, AccountUseRow, ReconcileAccountRow, ReconcileResponse, Spread } from "../types";
import { fmtCompact, fmtClock, fmtDateTime, fmtLatency, fmtMs, fmtNum, fmtUnit, shortAccountId } from "../format";
import { Button, Empty, ErrorLine, Meter, Pill, SearchInput, Segmented, useDebounced } from "../components/ui";
import { Icon } from "../components/Icon";
import { t } from "../i18n";

const fmtCost = (c: number): string => (c > 0 ? "$" + c.toFixed(4) : "--");
const PAGE = 50;

function rowName(r: { account_id: string; email?: string; display_name?: string }): string {
  return r.email || r.display_name || shortAccountId(r.account_id);
}

/** The account's name, with the ID under it when the name came from elsewhere. */
function AccountCell({ row, open, onToggle }: { row: { account_id: string; email?: string; display_name?: string }; open: boolean; onToggle: () => void }) {
  const name = rowName(row);
  return (
    <button type="button" className="expander" aria-expanded={open} onClick={onToggle} title={row.account_id}>
      <Icon name="chevronRight" size={14} className="chev" />
      <span className="min0">
        <span className="truncate cell-main" style={{ display: "block", maxWidth: 300 }}>{name}</span>
        {row.display_name && row.email && <span className="truncate cell-sub" style={{ display: "block", maxWidth: 300 }}>{row.display_name}</span>}
      </span>
    </button>
  );
}

function accountsLabel(n: number): string {
  return n === 1 ? t("1 个账号") : t("{n} 个账号", { n: fmtNum(n) });
}

function useToggleSet() {
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const toggle = (id: string) =>
    setOpen((s) => {
      const n = new Set(s);
      if (!n.delete(id)) n.add(id);
      return n;
    });
  return { open, toggle };
}

/* ───────── by account, then by model ───────── */

type UseSort = "output_ms" | "requests" | "tokens" | "cost" | "errors" | "avg_output_ms";

export function UsageByAccount() {
  const [text, setText] = useState("");
  const q = useDebounced(text.trim(), 300);
  const [sort, setSort] = useState<UseSort>("output_ms");
  const [limit, setLimit] = useState(PAGE);
  const { open, toggle } = useToggleSet();
  const res = usePoll(
    (signal) => api<AccountUseResponse>(`/admin/usage/accounts?sort=${sort}&limit=${limit}${q ? "&q=" + encodeURIComponent(q) : ""}`, { signal }),
    [sort, limit, q],
  );
  const d = res.data;

  if (!d) return res.error ? <ErrorLine onRetry={res.reload}>{res.error}</ErrorLine> : <div className="skeleton" style={{ height: 240 }} />;

  const maxOutput = Math.max(1, ...d.accounts.map((a) => a.output_ms));
  const hasLegacy = d.accounts.some((a) => a.models.some((m) => m.legacy));

  return (
    <section className="card" aria-labelledby="acct-model">
      <div className="card-head">
        <div>
          <h2 className="card-title" id="acct-model">{t("按账号看模型")}</h2>
          <p className="card-desc">
            {t("展开账号看它用了哪些模型。耗时分两段：首字延迟是从请求到第一个字，输出耗时是从第一个字到回复结束；Quick 按模型工作的时间计量，输出耗时更接近它。")}
          </p>
        </div>
      </div>
      {hasLegacy && <p className="field-hint" style={{ padding: "0 16px 10px" }}>{t("按模型的记录从 {since} 开始。更早的请求只有账号合计，展开账号能看到「升级前的累计」一行，Token 和账号总计都还在，只是没有模型、成本和耗时拆分。", { since: fmtDateTime(d.breakdown_since) })}</p>}
      <div className="toolbar">
        <SearchInput value={text} onChange={(v) => { setText(v); setLimit(PAGE); }} placeholder={t("搜索邮箱、名称或账号 ID")} label={t("搜索账号")} />
        <Segmented<UseSort>
          label={t("排序")}
          value={sort}
          onChange={(v) => { setSort(v); setLimit(PAGE); }}
          options={[
            { value: "output_ms", label: t("输出总时长"), title: t("模型输出的时间合计，最长的在前") },
            { value: "avg_output_ms", label: t("平均输出"), title: t("每个请求平均的输出耗时") },
            { value: "requests", label: t("请求数") },
            { value: "tokens", label: "Token" },
            { value: "cost", label: t("成本") },
            { value: "errors", label: t("失败") },
          ]}
        />
        <span className="toolbar-meta">{accountsLabel(d.total)}{d.models.length > 0 ? ` · ${d.models.length === 1 ? t("1 个模型") : t("{n} 个模型", { n: d.models.length })}` : ""}</span>
      </div>
      {d.accounts.length === 0 ? (
        <Empty title={q ? t("没有匹配的账号") : t("还没有按模型的记录")}>{q ? t("换个关键词试试。") : t("有请求经过网关后，这里会按账号和模型分开统计。")}</Empty>
      ) : (
        <div className="table-wrap">
          <table className="data">
            <thead>
              <tr>
                <th>{t("账号")}</th>
                <th className="num">{t("请求")}</th>
                <th className="num">{t("失败")}</th>
                <th className="num" title={t("输入 / 输出 Token")}>{t("输入 / 输出")}</th>
                <th className="num col-hide-md" title={t("缓存读 Token 和它占提示词的比例")}>{t("缓存读")}</th>
                <th className="num" title={t("只含按模型记录之后的请求")}>{t("成本")}</th>
                <th className="num" title={t("从请求到第一个字的平均时间")}>{t("首字延迟")}</th>
                <th className="num" title={t("从第一个字到回复结束的平均时间")}>{t("平均输出")}</th>
                <th>{t("输出总时长")}</th>
                <th className="num col-hide-md">{t("最近使用")}</th>
              </tr>
            </thead>
            <tbody>
              {d.accounts.map((a) => {
                const isOpen = open.has(a.account_id);
                return (
                  <Fragment key={a.account_id}>
                    <tr className={isOpen ? "is-selected" : ""}>
                      <td><AccountCell row={a} open={isOpen} onToggle={() => toggle(a.account_id)} /></td>
                      <td className="num mono">{fmtNum(a.requests)}</td>
                      <td className={`num mono${a.errors ? " t-err" : ""}`}>{fmtNum(a.errors)}</td>
                      <td className="num mono" title={t("合计 {n}", { n: fmtNum(a.total_tokens) })}>{fmtCompact(a.input_tokens)} / {fmtCompact(a.output_tokens)}</td>
                      <td className="num mono col-hide-md" title={t("缓存读 Token；括号内是占提示词的比例")}>
                        <span className="cache-tok">{fmtCompact(a.cache_read_tokens)}</span> <span className="t-muted">({a.total_tokens ? a.cache_hit_rate_percent.toFixed(0) + "%" : "--"})</span>
                      </td>
                      <td className="num mono">{fmtCost(a.cost_usd)}</td>
                      <td className="num mono">{fmtLatency(a.avg_ttft_ms)}</td>
                      <td className="num mono">{fmtLatency(a.avg_output_ms)}</td>
                      <td style={{ minWidth: 120 }}>
                        <div className="mono">{fmtMs(a.output_ms)}</div>
                        <Meter value={(a.output_ms / maxOutput) * 100} label={t("输出总时长（相对本页最长的账号）")} tone="ok" />
                      </td>
                      <td className="num mono col-hide-md">{fmtDateTime(a.last_used_at)}</td>
                    </tr>
                    {isOpen && <ModelRows account={a} />}
                  </Fragment>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {d.total > d.accounts.length && (
        <div className="row-between" style={{ padding: "10px 16px", borderTop: "1px solid var(--border)" }}>
          <span className="t-caption">{t("显示 {shown} / {total} 个账号", { shown: fmtNum(d.accounts.length), total: fmtNum(d.total) })}</span>
          <Button size="sm" variant="ghost" loading={res.loading} onClick={() => setLimit((n) => Math.min(n + 150, 500))} disabled={limit >= 500}>
            {limit >= 500 ? t("最多显示 500 个，请用搜索缩小范围") : t("显示更多")}
          </Button>
        </div>
      )}
    </section>
  );
}

function ModelRows({ account }: { account: AccountUseRow }) {
  return (
    <tr>
      <td colSpan={10} className="subcell">
        <table className="data subtable" aria-label={t("{name} 的模型用量", { name: rowName(account) })}>
          <thead>
            <tr>
              <th>{t("模型")}</th>
              <th className="num">{t("请求")}</th>
              <th className="num">{t("失败")}</th>
              <th className="num" title={t("输入 / 输出 Token")}>{t("输入 / 输出")}</th>
              <th className="num col-hide-md">{t("缓存读")}</th>
              <th className="num col-hide-md">{t("命中")}</th>
              <th className="num">{t("成本")}</th>
              <th className="num">{t("首字延迟")}</th>
              <th className="num">{t("平均输出")}</th>
              <th className="num">{t("输出总时长")}</th>
              <th className="num col-hide-md">{t("占该账号")}</th>
            </tr>
          </thead>
          <tbody>
            {account.models.map((m) => (
              <tr key={m.model}>
                <td className="mono cell-main">
                  {m.legacy ? <span className="t-muted" title={t("这些请求是按模型记录上线前处理的，只有账号合计，没有模型、成本和耗时拆分。")}>{t("升级前的累计（未按模型）")}</span> : m.model}
                </td>
                <td className="num mono">{fmtNum(m.requests)}</td>
                <td className={`num mono${m.errors ? " t-err" : ""}`}>{fmtNum(m.errors)}</td>
                <td className="num mono">{fmtCompact(m.input_tokens)} / {fmtCompact(m.output_tokens)}</td>
                <td className="num mono col-hide-md cache-tok">{fmtCompact(m.cache_read_tokens)}</td>
                <td className="num mono col-hide-md">{m.total_tokens ? m.cache_hit_rate_percent.toFixed(1) + "%" : "--"}</td>
                <td className="num mono">{fmtCost(m.cost_usd)}</td>
                <td className="num mono">{fmtLatency(m.avg_ttft_ms)}</td>
                <td className="num mono">{fmtLatency(m.avg_output_ms)}</td>
                <td className="num mono">{fmtMs(m.output_ms)}</td>
                <td className="num mono col-hide-md">{account.output_ms > 0 && !m.legacy ? Math.round((m.output_ms / account.output_ms) * 100) + "%" : "--"}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </td>
    </tr>
  );
}

/* ───────── quota against the fitted formulas ───────── */

type ReconSort = "units" | "ratio" | "windows" | "outside";

/** A coefficient as the gateway reports it, without float noise (0.0000193, 160,000). */
const fmtCoef = (n: number): string => n.toLocaleString("en-US", { maximumSignificantDigits: 6 });
const fmtPct = (n: number): string => String(Math.round(n * 10) / 10) + "%";
const fmtRatio = (r: number): string => "×" + r.toFixed(2);
/** Accounts whose ratio is outside this band meter differently from the formula. */
const ratioOff = (r: number): boolean => r > 1.5 || r < 0.67;

export function UsageReconcile() {
  const [text, setText] = useState("");
  const q = useDebounced(text.trim(), 300);
  const [sort, setSort] = useState<ReconSort>("units");
  const [limit, setLimit] = useState(PAGE);
  const { open, toggle } = useToggleSet();
  const res = usePoll(
    (signal) => api<ReconcileResponse>(`/admin/usage/reconcile?sort=${sort}&limit=${limit}${q ? "&q=" + encodeURIComponent(q) : ""}`, { signal }),
    [sort, limit, q],
  );
  const d = res.data;

  if (!d) return res.error ? <ErrorLine onRetry={res.reload}>{res.error}</ErrorLine> : <div className="skeleton" style={{ height: 240 }} />;

  const mm = d.model.monthly;
  const sm = d.model.session;
  const hours = sm.window_hours;
  const mo = d.monthly;
  const se = d.session;
  const note = { padding: "10px 16px", borderTop: "1px solid var(--border)" } as const;
  const spreadSub = (s: Spread): string => t("账号中位数 {median}，中间一半 {p25} – {p75}", { median: fmtRatio(s.median), p25: fmtRatio(s.p25), p75: fmtRatio(s.p75) });

  return (
    <>
      <section className="card" aria-labelledby="recon-how">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="recon-how">{t("配额按两条公式预测")}</h2>
            <p className="card-desc">
              {t("对每一次尝试（失败的、被重试换到别的账号的也算在跑它的账号上），网关按下面两条公式预测它该扣多少配额，再和 Quick 实际报的用量相比。比值 = 实际 ÷ 预测，接近 1 说明这个账号的计量和公式一致。")}
            </p>
          </div>
        </div>
        <p className="field-hint" style={note}>
          <strong>{t("月度（agent 分钟）")}</strong>{" "}
          {t("用量（秒）= {first} × 首字前耗时 + {stream} × 首字后耗时 + 缓存读 Token ÷ {read} + 缓存写 Token ÷ {write}；每 {sec} 秒为 1 单位。", {
            first: fmtCoef(mm.first_weight), stream: fmtCoef(mm.stream_weight), read: fmtCoef(mm.cache_read_tokens_per_sec), write: fmtCoef(mm.cache_write_tokens_per_sec), sec: fmtCoef(mm.sec_per_unit),
          })}{" "}
          {t("首字前耗时从尝试开始算到第一段回复文字（思考也算在内），首字后耗时从第一段文字算到尝试结束。")}
        </p>
        <p className="field-hint" style={note}>
          <strong>{t("会话（{hours} 小时滚动窗口）", { hours })}</strong>{" "}
          {t("用量（秒）= {output} × 输出 Token + {read} × 缓存读 Token + {write} × 缓存写 Token；每 {sec} 秒为 1%。Quick 不报告重置时间，旧的用量会自己滚出窗口，所以读数要和滚动 {hours} 小时的预测值相比。", {
            output: fmtCoef(sm.output_sec_per_token), read: fmtCoef(sm.cache_read_sec_per_token), write: fmtCoef(sm.cache_write_sec_per_token), sec: fmtCoef(sm.sec_per_percent), hours,
          })}
        </p>
        <p className="field-hint" style={note}>
          {t("Quick 记月度用量会晚几分钟，还一批一批地记：最后一次请求之后不久涨上来的用量算「晚记账」，归到之前的流量上，计入比值。更晚、期间没有请求的才算网关外用量（网页版 Quick 或别的网关），不计入比值。")}
        </p>
        <p className="field-hint" style={note}>
          {t("系数来自对试用账号的探测，是近似值。窗口数不到 {min} 的账号不参与月度比较；比值低于 0.67 或高于 1.5，说明这个账号的计量方式不同，或它的流量不全是网关看到的。一条回复在超时后仍在 Quick 里继续跑，也会把比值拉高。", { min: d.min_windows })}
        </p>
      </section>

      <section className="card" aria-labelledby="recon-monthly">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="recon-monthly">{t("月度用量")}</h2>
            <p className="card-desc">{t("从 {time} 开始统计；只有窗口数够的账号进入预测和比值。", { time: fmtDateTime(d.counting_since) })}</p>
          </div>
        </div>
        <section className="statstrip" aria-label={t("月度用量")} style={{ borderTop: "1px solid var(--border)" }}>
          <Stat label={t("月度用量")} value={fmtUnit(mo.units)} sub={t("{windows} 个窗口 · {accounts} 个账号", { windows: fmtNum(mo.windows), accounts: fmtNum(mo.accounts) })} />
          <Stat label={t("预测用量")} value={fmtUnit(mo.predicted_units)} sub={t("同一批窗口按公式算出的用量")} />
          <Stat label={t("实际 / 预测")} value={mo.enough > 0 ? fmtRatio(mo.ratio) : "--"} sub={mo.enough > 0 ? t("只算窗口 ≥ {min} 的 {enough} 个账号；{spread}", { min: d.min_windows, enough: fmtNum(mo.enough), spread: spreadSub(mo.spread) }) : t("还没有窗口数够的账号")} />
          <Stat label={t("Quick 晚几分钟才记账")} value={fmtUnit(mo.late_units)} sub={t("已计入用量和比值，不算网关外用量")} />
          <Stat label={t("网关外用量")} value={fmtUnit(mo.outside_units)} sub={mo.outside_units > 0 ? t("{n} 个窗口，不计入比值", { n: fmtNum(mo.outside_windows) }) : t("没有网关之外的用量")} />
        </section>
      </section>

      <section className="card" aria-labelledby="recon-session">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="recon-session">{t("会话用量（{hours} 小时滚动）", { hours })}</h2>
            <p className="card-desc">{t("读数和滚动预测值相比。账号要有 {hours} 小时的请求记录，读数才算样本，刚启动时不会被当成网关外用量。", { hours })}</p>
          </div>
        </div>
        <section className="statstrip" aria-label={t("会话用量（{hours} 小时滚动）", { hours })} style={{ borderTop: "1px solid var(--border)" }}>
          <Stat label={t("读数样本")} value={fmtNum(se.samples)} sub={t("{n} 个账号有读数", { n: fmtNum(se.accounts) })} />
          <Stat label={t("已用 / 预测")} value={se.samples > 0 ? `${fmtPct(se.used_percent)} / ${fmtPct(se.predicted_percent)}` : "--"} sub={t("每次读数的平均值，只含有 {hours} 小时记录的读数", { hours })} />
          <Stat label={t("实际 / 预测")} value={se.samples > 0 ? fmtRatio(se.ratio) : "--"} sub={se.samples > 0 ? spreadSub(se.spread) : t("还没有可比较的读数")} />
          <Stat label={t("够 {hours} 小时记录的账号", { hours })} value={`${fmtNum(se.covered)} / ${fmtNum(se.accounts)}`} sub={t("记录不足的账号不参与比较")} />
        </section>
      </section>

      <section className="card" aria-labelledby="recon-models">
        <div className="card-head">
          <div><h2 className="card-title" id="recon-models">{t("按模型")}</h2><p className="card-desc">{t("只有一个模型的窗口才能算进来，所以能看出公式对哪个模型偏高或偏低。只含月度用量。")}</p></div>
        </div>
        {d.models.length === 0 ? <Empty title={t("还没有只用了一个模型的窗口")} /> : (
          <div className="table-wrap">
            <table className="data">
              <thead>
                <tr>
                  <th>{t("模型")}</th>
                  <th className="num">{t("账号")}</th>
                  <th className="num">{t("窗口")}</th>
                  <th className="num">{t("配额单位")}</th>
                  <th className="num">{t("预测单位")}</th>
                  <th className="num">{t("实际 / 预测")}</th>
                </tr>
              </thead>
              <tbody>
                {d.models.filter((m) => m.windows > 0).map((m) => (
                  <tr key={m.model}>
                    <td className="mono cell-main">{m.model}</td>
                    <td className="num mono">{fmtNum(m.accounts)}</td>
                    <td className="num mono">{fmtNum(m.windows)}</td>
                    <td className="num mono">{fmtUnit(m.units)}</td>
                    <td className="num mono">{fmtUnit(m.predicted_units)}</td>
                    <td className="num mono">{m.predicted_units > 0 ? fmtRatio(m.ratio) : "--"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <section className="card" aria-labelledby="recon-accts">
        <div className="card-head">
          <div><h2 className="card-title" id="recon-accts">{t("按账号")}</h2><p className="card-desc">{t("比值 = 实际 ÷ 预测。窗口数够了而比值低于 0.67 或高于 1.5 的账号会标出来；会话读数要账号有 {hours} 小时的请求记录才算。", { hours })}</p></div>
        </div>
        <div className="toolbar">
          <SearchInput value={text} onChange={(v) => { setText(v); setLimit(PAGE); }} placeholder={t("搜索邮箱、名称或账号 ID")} label={t("搜索账号")} />
          <Segmented<ReconSort>
            label={t("排序")}
            value={sort}
            onChange={(v) => { setSort(v); setLimit(PAGE); }}
            options={[
              { value: "units", label: t("配额单位") },
              { value: "ratio", label: t("实际 / 预测"), title: t("月度实际用量除以预测用量，高的在前") },
              { value: "windows", label: t("窗口数") },
              { value: "outside", label: t("网关外用量"), title: t("配额涨了但没有请求经过本网关的用量") },
            ]}
          />
          <span className="toolbar-meta">{accountsLabel(d.total)}</span>
        </div>
        {d.accounts.length === 0 ? (
          <Empty title={q ? t("没有匹配的账号") : t("还没有可比较的配额读数")}>{q ? t("换个关键词试试。") : t("账号拉取配额两次以上、且期间有请求，才会出现在这里。")}</Empty>
        ) : (
          <div className="table-wrap">
            <table className="data">
              <thead>
                <tr>
                  <th rowSpan={2}>{t("账号")}</th>
                  <th colSpan={5} className="num">{t("月度（agent 分钟）")}</th>
                  <th colSpan={3} className="num">{t("会话（{hours} 小时）", { hours })}</th>
                </tr>
                <tr>
                  <th className="num">{t("窗口")}</th>
                  <th className="num">{t("配额单位")}</th>
                  <th className="num">{t("预测单位")}</th>
                  <th className="num">{t("实际 / 预测")}</th>
                  <th className="num" title={t("配额涨了，但期间没有请求经过本网关")}>{t("网关外用量")}</th>
                  <th className="num">{t("已用")}</th>
                  <th className="num">{t("预测")}</th>
                  <th className="num">{t("实际 / 预测")}</th>
                </tr>
              </thead>
              <tbody>
                {d.accounts.map((a) => {
                  const m = a.monthly;
                  const s = a.session;
                  const isOpen = open.has(a.account_id);
                  return (
                    <Fragment key={a.account_id}>
                      <tr className={isOpen ? "is-selected" : ""}>
                        <td><AccountCell row={a} open={isOpen} onToggle={() => toggle(a.account_id)} /></td>
                        <td className="num mono">{fmtNum(m.windows)}</td>
                        <td className="num mono">
                          {fmtUnit(m.units)}
                          {m.late_units > 0 && <span className="cell-sub" style={{ display: "block" }} title={t("Quick 晚几分钟才记账的用量，已计入")}>{t("含晚记账 {n}", { n: fmtUnit(m.late_units) })}</span>}
                        </td>
                        <td className="num mono">{m.windows > 0 ? fmtUnit(m.predicted_units) : "--"}</td>
                        <td className="num"><Ratio ratio={m.ratio} enough={m.enough} windows={m.windows} min={d.min_windows} /></td>
                        <td className={`num mono${m.outside_units > 0 ? " t-warn" : ""}`}>{m.outside_units > 0 ? fmtUnit(m.outside_units) : "--"}</td>
                        {s.covered && s.samples > 0 ? (
                          <>
                            <td className="num mono">{fmtPct(s.used_percent)}</td>
                            <td className="num mono">{fmtPct(s.predicted_percent)}</td>
                            <td className="num mono">{fmtRatio(s.ratio)}</td>
                          </>
                        ) : (
                          <td colSpan={3} className="num t-muted" title={!s.covered && s.covered_from > 0 ? t("记录从 {time} 开始，满 {hours} 小时后才开始比较", { time: fmtDateTime(s.covered_from), hours }) : undefined}>
                            {s.covered ? t("还没有读数") : t("不足 {hours} 小时记录", { hours })}
                          </td>
                        )}
                      </tr>
                      {isOpen && <WindowRows account={a} />}
                    </Fragment>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
        {d.total > d.accounts.length && (
          <div className="row-between" style={{ padding: "10px 16px", borderTop: "1px solid var(--border)" }}>
            <span className="t-caption">{t("显示 {shown} / {total} 个账号", { shown: fmtNum(d.accounts.length), total: fmtNum(d.total) })}</span>
            <Button size="sm" variant="ghost" loading={res.loading} onClick={() => setLimit((n) => Math.min(n + 150, 500))} disabled={limit >= 500}>
              {limit >= 500 ? t("最多显示 500 个，请用搜索缩小范围") : t("显示更多")}
            </Button>
          </div>
        )}
      </section>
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

/** Actual ÷ predicted monthly units; flagged once the account has enough windows and strays from 1. */
function Ratio({ ratio, enough, windows, min }: { ratio: number; enough: boolean; windows: number; min: number }) {
  if (windows === 0) return <span className="t-muted">--</span>;
  if (!enough) return <span className="t-muted" title={t("窗口 {windows} / {min}，还不够比较", { windows, min })}>{t("样本不足")}</span>;
  const off = ratioOff(ratio);
  return <span className={`mono${off ? " t-warn" : ""}`} title={off ? t("偏离 1 太多：这个账号的计量方式可能不同，或它的流量不全是网关看到的") : undefined}>{fmtRatio(ratio)}</span>;
}

function WindowRows({ account }: { account: ReconcileAccountRow }) {
  const { monthly, session } = account;
  const models = monthly.models;
  const recent = monthly.recent;
  const samples = session.recent;
  return (
    <tr>
      <td colSpan={9} className="subcell">
        {models.length === 0 && recent.length === 0 && samples.length === 0 ? (
          <p className="field-hint" style={{ padding: "10px 16px" }}>{t("这个账号还没有可展示的窗口。")}</p>
        ) : (
          <div className="subgrid">
            {models.length > 0 && (
              <table className="data subtable" aria-label={t("{name} 各模型的窗口", { name: rowName(account) })}>
                <thead>
                  <tr><th>{t("只用一个模型的窗口")}</th><th className="num">{t("窗口")}</th><th className="num">{t("单位")}</th><th className="num">{t("预测单位")}</th><th className="num">{t("实际 / 预测")}</th></tr>
                </thead>
                <tbody>
                  {models.map((m) => (
                    <tr key={m.model}>
                      <td className="mono cell-main">{m.model}</td>
                      <td className="num mono">{fmtNum(m.windows)}</td>
                      <td className="num mono">{fmtUnit(m.units)}</td>
                      <td className="num mono">{fmtUnit(m.predicted_units)}</td>
                      <td className="num mono">{m.predicted_units > 0 ? fmtRatio(m.ratio) : "--"}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            {recent.length > 0 && (
              <table className="data subtable" aria-label={t("{name} 最近的窗口", { name: rowName(account) })}>
                <thead>
                  <tr><th>{t("最近的窗口")}</th><th className="num">{t("单位")}</th><th className="num">{t("预测单位")}</th><th className="num">{t("尝试")}</th><th className="col-hide-md">{t("模型")}</th></tr>
                </thead>
                <tbody>
                  {[...recent].reverse().map((w) => (
                    <tr key={w.from + "-" + w.to}>
                      <td className="mono">
                        {fmtDateTime(w.from)} – {fmtClock(w.to)}
                        {w.late && <> <Pill tone="info" title={t("Quick 晚几分钟才记上的用量，归到之前的流量上")}>{t("晚记账")}</Pill></>}
                      </td>
                      <td className="num mono">{fmtUnit(w.units)}</td>
                      <td className="num mono">{fmtUnit(w.predicted_units)}</td>
                      <td className="num mono">{fmtNum(w.attempts)}</td>
                      <td className="mono col-hide-md">{w.model || <span className="t-muted">{t("多个")}</span>}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            {samples.length > 0 && (
              <table className="data subtable" aria-label={t("{name} 最近的会话读数", { name: rowName(account) })}>
                <thead>
                  <tr><th>{t("最近的会话读数")}</th><th className="num">{t("已用")}</th><th className="num">{t("预测")}</th></tr>
                </thead>
                <tbody>
                  {[...samples].reverse().map((p) => (
                    <tr key={p.at}>
                      <td className="mono">{fmtDateTime(p.at)}</td>
                      <td className="num mono">{fmtPct(p.used_percent)}</td>
                      <td className="num mono">{fmtPct(p.predicted_percent)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </div>
        )}
      </td>
    </tr>
  );
}
