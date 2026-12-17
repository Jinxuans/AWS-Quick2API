import { Fragment, useState } from "react";
import { api } from "../api";
import { usePoll } from "../store";
import type { AccountUseResponse, AccountUseRow, ReconcileAccountRow, ReconcileKind, ReconcileResponse, ReconcileSummary, Spread } from "../types";
import { fmtCompact, fmtClock, fmtDateTime, fmtLatency, fmtMs, fmtNum, shortAccountId } from "../format";
import { Button, Empty, ErrorLine, Meter, Pill, SearchInput, Segmented, useDebounced } from "../components/ui";
import { Icon } from "../components/Icon";
import { t } from "../i18n";

const fmtSec = (s: number): string => (s > 0 ? s.toFixed(2) : "--");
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

/* ───────── quota against time ───────── */

type Counter = "monthly" | "session";
type ReconSort = "units" | "ratio" | "windows" | "outside";

const COUNTER_LABEL: Record<Counter, string> = { monthly: t("月度配额"), session: t("会话配额") };

export function UsageReconcile() {
  const [text, setText] = useState("");
  const q = useDebounced(text.trim(), 300);
  const [counter, setCounter] = useState<Counter>("monthly");
  const [sort, setSort] = useState<ReconSort>("units");
  const [limit, setLimit] = useState(PAGE);
  const { open, toggle } = useToggleSet();
  const res = usePoll(
    (signal) => api<ReconcileResponse>(`/admin/usage/reconcile?sort=${sort}&limit=${limit}${q ? "&q=" + encodeURIComponent(q) : ""}`, { signal }),
    [sort, limit, q],
  );
  const d = res.data;

  if (!d) return res.error ? <ErrorLine onRetry={res.reload}>{res.error}</ErrorLine> : <div className="skeleton" style={{ height: 240 }} />;

  const sum: ReconcileSummary = d[counter];
  const kindOf = (a: ReconcileAccountRow): ReconcileKind => a[counter];

  return (
    <>
      <section className="card" aria-labelledby="recon-how">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="recon-how">{t("配额与耗时对得上吗")}</h2>
            <p className="card-desc">
              {t("每次拉到配额，网关就看已用量涨了多少，并把这段时间里请求的输出耗时、总耗时和 Token 记在一起。涨得越稳定地对应其中一项，说明 Quick 就是按它计量的。")}{" "}
              {t("只统计窗口内有请求、且已用量上涨的区间；窗口数不到 {min} 的账号不参与比较。", { min: d.min_windows })}
            </p>
          </div>
          <Segmented<Counter>
            label={t("配额类型")}
            value={counter}
            onChange={setCounter}
            options={[{ value: "monthly", label: COUNTER_LABEL.monthly }, { value: "session", label: COUNTER_LABEL.session }]}
          />
        </div>
        <section className="statstrip" aria-label={t("{counter}汇总", { counter: COUNTER_LABEL[counter] })} style={{ borderTop: "1px solid var(--border)" }}>
          <Stat label={t("参与比较的账号")} value={`${fmtNum(sum.enough)} / ${fmtNum(sum.accounts)}`} sub={t("窗口 ≥ {min} 才算", { min: d.min_windows })} />
          <Stat label={t("窗口 / 配额单位")} value={`${fmtNum(sum.windows)} / ${fmtNum(sum.units)}`} sub={sum.outside_units > 0 ? t("另有 {n} 单位不是经本网关用掉的", { n: fmtNum(sum.outside_units) }) : t("没有网关之外的用量")} />
          <Stat label={t("输出秒 / 单位")} value={fmtSec(sum.output_sec_per_unit)} sub={t("合计输出 {time}", { time: fmtMs(sum.output_sec * 1000) })} />
        </section>
        <Spreads sum={sum} />
      </section>

      <section className="card" aria-labelledby="recon-models">
        <div className="card-head">
          <div><h2 className="card-title" id="recon-models">{t("按模型")}</h2><p className="card-desc">{t("只有一个模型的窗口才能算进来，所以模型之间的差别比账号之间的更能看出计量方式。")}</p></div>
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
                  <th className="num">{t("输出秒 / 单位")}</th>
                  <th className="num">{t("耗时秒 / 单位")}</th>
                </tr>
              </thead>
              <tbody>
                {d.models.filter((m) => m[counter].windows > 0).map((m) => (
                  <tr key={m.model}>
                    <td className="mono cell-main">{m.model}</td>
                    <td className="num mono">{fmtNum(m[counter].accounts)}</td>
                    <td className="num mono">{fmtNum(m[counter].windows)}</td>
                    <td className="num mono">{fmtNum(m[counter].units)}</td>
                    <td className="num mono">{fmtSec(m[counter].output_sec_per_unit)}</td>
                    <td className="num mono">{fmtSec(m[counter].latency_sec_per_unit)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <section className="card" aria-labelledby="recon-accts">
        <div className="card-head">
          <div><h2 className="card-title" id="recon-accts">{t("按账号")}</h2><p className="card-desc">{t("「对中位数」是这个账号每单位的输出秒数除以所有账号的中位数；明显偏离 1 的账号，可能走了不同的计费方式。")}</p></div>
        </div>
        <div className="toolbar">
          <SearchInput value={text} onChange={(v) => { setText(v); setLimit(PAGE); }} placeholder={t("搜索邮箱、名称或账号 ID")} label={t("搜索账号")} />
          <Segmented<ReconSort>
            label={t("排序")}
            value={sort}
            onChange={(v) => { setSort(v); setLimit(PAGE); }}
            options={[
              { value: "units", label: t("配额单位") },
              { value: "ratio", label: t("输出秒/单位"), title: t("每单位的输出秒数，高的在前") },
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
                  <th>{t("账号")}</th>
                  <th className="num">{t("窗口")}</th>
                  <th className="num">{t("配额单位")}</th>
                  <th className="num">{t("输出秒 / 单位")}</th>
                  <th className="num col-hide-md">{t("耗时秒 / 单位")}</th>
                  <th className="num col-hide-md">{t("Token / 单位")}</th>
                  <th className="num">{t("对中位数")}</th>
                  <th className="num col-hide-md" title={t("配额涨了，但期间没有请求经过本网关")}>{t("网关外用量")}</th>
                </tr>
              </thead>
              <tbody>
                {d.accounts.map((a) => {
                  const k = kindOf(a);
                  const isOpen = open.has(a.account_id);
                  return (
                    <Fragment key={a.account_id}>
                      <tr className={isOpen ? "is-selected" : ""}>
                        <td><AccountCell row={a} open={isOpen} onToggle={() => toggle(a.account_id)} /></td>
                        <td className="num mono">{fmtNum(k.windows)}</td>
                        <td className="num mono">{fmtNum(k.units)}</td>
                        <td className="num mono">{fmtSec(k.output_sec_per_unit)}</td>
                        <td className="num mono col-hide-md">{fmtSec(k.latency_sec_per_unit)}</td>
                        <td className="num mono col-hide-md">{k.tokens_per_unit > 0 ? fmtCompact(k.tokens_per_unit) : "--"}</td>
                        <td className="num"><Ratio k={k} min={d.min_windows} /></td>
                        <td className={`num mono col-hide-md${k.outside_units > 0 ? " t-warn" : ""}`}>{k.outside_units > 0 ? fmtNum(k.outside_units) : "--"}</td>
                      </tr>
                      {isOpen && <WindowRows account={a} kind={k} />}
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

/** How tight each measure's per-unit ratio is across accounts; the tightest is the one the quota follows most closely. */
function Spreads({ sum }: { sum: ReconcileSummary }) {
  const rows: { key: string; label: string; unit: string; s: Spread; digits: number }[] = [
    { key: "output", label: t("输出耗时"), unit: t("秒 / 单位"), s: sum.output, digits: 2 },
    { key: "latency", label: t("总耗时"), unit: t("秒 / 单位"), s: sum.latency, digits: 2 },
    { key: "tokens", label: "Token", unit: t("个 / 单位"), s: sum.tokens, digits: 0 },
  ];
  // Spread relative to the median, so seconds and tokens can be compared.
  const rel = (s: Spread) => (s.median > 0 ? (s.p75 - s.p25) / s.median : Infinity);
  const comparable = sum.enough >= 2 && rows.every((r) => r.s.median > 0);
  const tightest = comparable ? rows.reduce((a, b) => (rel(b.s) < rel(a.s) ? b : a)).key : "";

  if (!comparable) {
    return <p className="field-hint" style={{ padding: "12px 16px", borderTop: "1px solid var(--border)" }}>{t("至少要有 2 个账号的窗口数够了，才能比较哪一项最接近配额的计量。")}</p>;
  }
  return (
    <div className="table-wrap" style={{ borderTop: "1px solid var(--border)" }}>
      <table className="data">
        <thead>
          <tr>
            <th>{t("计量口径")}</th>
            <th className="num">{t("中位数")}</th>
            <th className="num">{t("中间一半账号的范围")}</th>
            <th className="num" title={t("范围宽度除以中位数；越小，各账号之间越一致")}>{t("离散度")}</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r.key}>
              <td className="cell-main">{r.label} <span className="t-muted">· {r.unit}</span></td>
              <td className="num mono">{r.s.median.toFixed(r.digits)}</td>
              <td className="num mono">{r.s.p25.toFixed(r.digits)} – {r.s.p75.toFixed(r.digits)}</td>
              <td className="num mono">{Math.round(rel(r.s) * 100)}%</td>
              <td>{r.key === tightest && <Pill tone="ok" title={t("各账号的比值最一致，Quick 的计量最可能跟它走")}>{t("最一致")}</Pill>}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Ratio({ k, min }: { k: ReconcileKind; min: number }) {
  if (!k.enough || !k.ratio_to_median) return <span className="t-muted" title={t("窗口 {windows} / {min}，还不够比较", { windows: k.windows, min })}>{t("样本不足")}</span>;
  const off = k.ratio_to_median > 1.5 || k.ratio_to_median < 1 / 1.5;
  return <span className={`mono${off ? " t-warn" : ""}`}>×{k.ratio_to_median.toFixed(2)}</span>;
}

function WindowRows({ account, kind }: { account: ReconcileAccountRow; kind: ReconcileKind }) {
  const models = kind.models ?? [];
  const recent = kind.recent ?? [];
  return (
    <tr>
      <td colSpan={8} className="subcell">
        {models.length === 0 && recent.length === 0 ? (
          <p className="field-hint" style={{ padding: "10px 16px" }}>{t("这个账号还没有可展示的窗口。")}</p>
        ) : (
          <div className="subgrid">
            {models.length > 0 && (
              <table className="data subtable" aria-label={t("{name} 各模型的窗口", { name: rowName(account) })}>
                <thead>
                  <tr><th>{t("只用一个模型的窗口")}</th><th className="num">{t("窗口")}</th><th className="num">{t("单位")}</th><th className="num">{t("输出秒 / 单位")}</th></tr>
                </thead>
                <tbody>
                  {models.map((m) => (
                    <tr key={m.model}>
                      <td className="mono cell-main">{m.model}</td>
                      <td className="num mono">{fmtNum(m.windows)}</td>
                      <td className="num mono">{fmtNum(m.units)}</td>
                      <td className="num mono">{fmtSec(m.output_sec_per_unit)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            {recent.length > 0 && (
              <table className="data subtable" aria-label={t("{name} 最近的窗口", { name: rowName(account) })}>
                <thead>
                  <tr><th>{t("最近的窗口")}</th><th className="num">{t("单位")}</th><th className="num">{t("请求")}</th><th className="num">{t("输出秒")}</th><th className="num col-hide-md">{t("耗时秒")}</th><th className="col-hide-md">{t("模型")}</th></tr>
                </thead>
                <tbody>
                  {[...recent].reverse().map((w) => (
                    <tr key={w.from + "-" + w.to}>
                      <td className="mono">{fmtDateTime(w.from)} – {fmtClock(w.to)}</td>
                      <td className="num mono">{fmtNum(w.units)}</td>
                      <td className="num mono">{fmtNum(w.requests)}</td>
                      <td className="num mono">{fmtSec(w.output_sec)}</td>
                      <td className="num mono col-hide-md">{fmtSec(w.latency_sec)}</td>
                      <td className="mono col-hide-md">{w.model || <span className="t-muted">{t("多个")}</span>}</td>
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
