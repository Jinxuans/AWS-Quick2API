import type { RequestRecord, TokenCount } from "../types";
import { fmtClock, fmtCompact, fmtElapsed, fmtLatency, fmtNum, sessionHue, shortAccountId, statusText } from "../format";
import { t } from "../i18n";
import { useRequestLink } from "../requestLink";
import { Empty, Pill } from "./ui";

// Output speed counts only the generation phase, after the first output.
function tps(r: RequestRecord): string {
  const ttft = r.ttft_ms ?? 0;
  const gen = r.latency_ms - ttft;
  if (ttft <= 0 || r.output_tokens <= 0 || gen < 100) return "--";
  return (r.output_tokens / (gen / 1000)).toFixed(1);
}

export function SessionChip({ id, isNew, onSession }: { id: string; isNew?: boolean; onSession?: (id: string) => void }) {
  const style = { ["--sess-h" as string]: sessionHue(id) };
  const body = (
    <>
      {id.slice(-6)}
      {isNew && <span className="sess-new">{t("新")}</span>}
    </>
  );
  if (!onSession) return <span className="sess-chip" style={style} title={id}>{body}</span>;
  return (
    <button type="button" className="sess-chip sess-btn" style={style} title={t("只看会话 {id}", { id })} onClick={(e) => { e.stopPropagation(); onSession(id); }}>
      {body}
    </button>
  );
}

function breakdown(kind: "upstream" | "local", tc: TokenCount, billed: boolean): string {
  const v = { input: fmtNum(tc.input_tokens), read: fmtNum(tc.cache_read_tokens), write: fmtNum(tc.cache_write_tokens), output: fmtNum(tc.output_tokens) };
  if (kind === "upstream") {
    return billed
      ? t("Quick 上游报告（计费）：输入 {input} · 缓存读 {read} · 缓存写 {write} · 输出 {output}", v)
      : t("Quick 上游报告：输入 {input} · 缓存读 {read} · 缓存写 {write} · 输出 {output}", v);
  }
  return billed
    ? t("本地计数（计费）：输入 {input} · 缓存读 {read} · 缓存写 {write} · 输出 {output}", v)
    : t("本地计数：输入 {input} · 缓存读 {read} · 缓存写 {write} · 输出 {output}", v);
}

function TokensCell({ tc }: { tc: TokenCount }) {
  return (
    <>
      {fmtCompact(tc.total_tokens)}
      {tc.cache_read_tokens > 0 && <span className="cache-tok"> / {fmtCompact(tc.cache_read_tokens)}</span>}
    </>
  );
}

function StatusCell({ r }: { r: RequestRecord }) {
  if (r.status === "ok") return r.cached ? <Pill tone="info" title={t("回复缓存命中，未发给 Quick")}>{t("缓存")}</Pill> : <Pill tone="ok">{r.http_status || 200}</Pill>;
  if (r.status === "interrupted") return <Pill tone="warn" title={t("网关停止时这个请求还没结束")}>{statusText(r.status)}</Pill>;
  return <Pill tone="err" title={r.status}>{r.http_status || r.status}</Pill>;
}

export function RequestsTable({ rows, limit, detailed, onSession }: { rows: RequestRecord[]; limit?: number; detailed?: boolean; onSession?: (id: string) => void }) {
  const link = useRequestLink();
  const list = limit ? rows.slice(0, limit) : rows;
  if (list.length === 0) return <Empty title={t("没有请求记录")} />;
  return (
    <div className="table-wrap">
      <table className="data">
        <thead>
          <tr>
            <th>{t("时间")}</th>
            <th>{t("模型")}</th>
            <th className="col-hide-sm">{t("账号")}</th>
            <th className="col-hide-md">{t("会话")}</th>
            <th className="num">{detailed ? t("上游 Token / 缓存") : t("Token / 缓存")}</th>
            {detailed && <th className="num col-hide-sm" title={t("网关按客户端请求自己数的量，每个 Key 都记；标「计费」的请求按它计费")}>{t("本地 Token / 缓存")}</th>}
            <th className="num col-hide-sm">{t("首字 / 总耗时")}</th>
            {detailed && <th className="num col-hide-md">{t("速度")}</th>}
            {detailed && <th className="col-hide-md">{t("标记")}</th>}
            <th>{t("请求状态")}</th>
          </tr>
        </thead>
        <tbody>
          {list.map((r) => {
            const clickable = link.enabled && !!r.id;
            const requested = r.requested_model || r.model;
            const served = r.served_model || (r.requested_model ? "" : r.model);
            return (
              <tr
                key={r.id + r.timestamp}
                className={clickable ? "row-link" : ""}
                tabIndex={clickable ? 0 : undefined}
                title={clickable ? t("查看请求详情") : undefined}
                onClick={clickable ? () => link.open(r.id, r.session_id) : undefined}
                onKeyDown={clickable ? (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); link.open(r.id, r.session_id); } } : undefined}
              >
                <td className="mono">{fmtClock(r.timestamp)}</td>
                <td>
                  <div className="mono cell-main truncate" style={{ maxWidth: 220 }} title={r.requested_model ? t("请求模型") : undefined}>{requested}</div>
                  {served && served !== requested && <div className="cell-sub mono truncate" style={{ maxWidth: 220 }} title={t("实际模型")}>{served}</div>}
                </td>
                <td className="col-hide-sm"><div className="truncate" style={{ maxWidth: 220 }} title={r.account_id}>{r.account_id ? shortAccountId(r.account_id) : "-"}</div></td>
                <td className="col-hide-md">
                  {r.session_id ? <SessionChip id={r.session_id} isNew={r.session_new} onSession={onSession} /> : "-"}
                </td>
                <td className="num mono" title={detailed ? breakdown("upstream", r, !!r.local && !r.billed_local) : undefined}>
                  <TokensCell tc={r} />
                </td>
                {detailed && (
                  <td className="num mono col-hide-sm" title={r.local ? breakdown("local", r.local, !!r.billed_local) : t("没有本地计数：Quick 没报用量，或请求早于本地计数")}>
                    {r.billed_local && <><span className="tag">{t("计费")}</span> </>}
                    {r.local ? <TokensCell tc={r.local} /> : "-"}
                  </td>
                )}
                <td className="num mono col-hide-sm">{r.ttft_ms ? fmtLatency(r.ttft_ms) : "--"} / {fmtElapsed(r.latency_ms)}</td>
                {detailed && <td className="num mono col-hide-md">{tps(r)}{tps(r) !== "--" && <span className="t-muted"> tok/s</span>}</td>}
                {detailed && (
                  <td className="col-hide-md">
                    <span className="tags">
                      {r.stream && <span className="tag">SSE</span>}
                      {(r.tool_calls ?? 0) > 0 && <span className="tag">tools:{r.tool_calls}</span>}
                      {r.warm && <span className="tag" title={t("使用了提前拨好的备用连接")}>{t("热连接")}</span>}
                    </span>
                  </td>
                )}
                <td><StatusCell r={r} /></td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
