import type { RequestRecord, TokenCount } from "../types";
import { fmtClock, fmtCompact, fmtElapsed, fmtLatency, fmtNum, sessionHue, shortAccountId } from "../format";
import { useRequestLink } from "../requestLink";
import { Empty, Pill } from "./ui";

// Output speed counts only the generation phase, after the first output.
function tps(r: RequestRecord): string {
  const ttft = r.ttft_ms ?? 0;
  const gen = r.latency_ms - ttft;
  if (ttft <= 0 || r.output_tokens <= 0 || gen < 100) return "--";
  return (r.output_tokens / (gen / 1000)).toFixed(1);
}

function SessionChip({ r, onSession }: { r: RequestRecord; onSession?: (id: string) => void }) {
  const id = r.session_id!;
  const style = { ["--sess-h" as string]: sessionHue(id) };
  const body = (
    <>
      {id.slice(-6)}
      {r.session_new && <span className="sess-new">新</span>}
    </>
  );
  if (!onSession) return <span className="sess-chip" style={style} title={id}>{body}</span>;
  return (
    <button type="button" className="sess-chip sess-btn" style={style} title={"只看会话 " + id} onClick={(e) => { e.stopPropagation(); onSession(id); }}>
      {body}
    </button>
  );
}

function breakdown(label: string, t: TokenCount, billed: boolean): string {
  return `${label}${billed ? "（计费）" : ""}：输入 ${fmtNum(t.input_tokens)} · 缓存读 ${fmtNum(t.cache_read_tokens)} · 缓存写 ${fmtNum(t.cache_write_tokens)} · 输出 ${fmtNum(t.output_tokens)}`;
}

function TokensCell({ t }: { t: TokenCount }) {
  return (
    <>
      {fmtCompact(t.total_tokens)}
      {t.cache_read_tokens > 0 && <span className="cache-tok"> / {fmtCompact(t.cache_read_tokens)}</span>}
    </>
  );
}

function StatusCell({ r }: { r: RequestRecord }) {
  if (r.status === "ok") return r.cached ? <Pill tone="info" title="回复缓存命中，未发给 Quick">缓存</Pill> : <Pill tone="ok">{r.http_status || 200}</Pill>;
  return <Pill tone="err" title={r.status}>{r.http_status || r.status}</Pill>;
}

export function RequestsTable({ rows, limit, detailed, onSession }: { rows: RequestRecord[]; limit?: number; detailed?: boolean; onSession?: (id: string) => void }) {
  const link = useRequestLink();
  const list = limit ? rows.slice(0, limit) : rows;
  if (list.length === 0) return <Empty title="没有请求记录" />;
  return (
    <div className="table-wrap">
      <table className="data">
        <thead>
          <tr>
            <th>时间</th>
            <th>模型</th>
            <th className="col-hide-sm">账号</th>
            <th className="col-hide-md">会话</th>
            <th className="num">{detailed ? "上游 Token / 缓存" : "Token / 缓存"}</th>
            {detailed && <th className="num col-hide-sm" title="网关按客户端请求自己数的量，每个 Key 都记；标「计费」的请求按它计费">本地 Token / 缓存</th>}
            <th className="num col-hide-sm">首字 / 总耗时</th>
            {detailed && <th className="num col-hide-md">速度</th>}
            {detailed && <th className="col-hide-md">标记</th>}
            <th>状态</th>
          </tr>
        </thead>
        <tbody>
          {list.map((r) => {
            const clickable = link.enabled && !!r.id;
            return (
              <tr
                key={r.id + r.timestamp}
                className={clickable ? "row-link" : ""}
                tabIndex={clickable ? 0 : undefined}
                title={clickable ? "查看请求详情" : undefined}
                onClick={clickable ? () => link.open(r.id) : undefined}
                onKeyDown={clickable ? (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); link.open(r.id); } } : undefined}
              >
                <td className="mono">{fmtClock(r.timestamp)}</td>
                <td>
                  <div className="mono cell-main truncate" style={{ maxWidth: 220 }}>{r.model}</div>
                  {r.served_model && r.served_model !== r.model && <div className="cell-sub mono truncate" style={{ maxWidth: 220 }}>{r.served_model}</div>}
                </td>
                <td className="col-hide-sm"><div className="truncate" style={{ maxWidth: 220 }} title={r.account_id}>{r.account_id ? shortAccountId(r.account_id) : "-"}</div></td>
                <td className="col-hide-md">
                  {r.session_id ? <SessionChip r={r} onSession={onSession} /> : "-"}
                </td>
                <td className="num mono" title={detailed ? breakdown("Quick 上游报告", r, !!r.local && !r.billed_local) : undefined}>
                  <TokensCell t={r} />
                </td>
                {detailed && (
                  <td className="num mono col-hide-sm" title={r.local ? breakdown("本地计数", r.local, !!r.billed_local) : "没有本地计数：Quick 没报用量，或请求早于本地计数"}>
                    {r.billed_local && <><span className="tag">计费</span> </>}
                    {r.local ? <TokensCell t={r.local} /> : "-"}
                  </td>
                )}
                <td className="num mono col-hide-sm">{r.ttft_ms ? fmtLatency(r.ttft_ms) : "--"} / {fmtElapsed(r.latency_ms)}</td>
                {detailed && <td className="num mono col-hide-md">{tps(r)}{tps(r) !== "--" && <span className="t-muted"> tok/s</span>}</td>}
                {detailed && (
                  <td className="col-hide-md">
                    <span className="tags">
                      {r.stream && <span className="tag">SSE</span>}
                      {(r.tool_calls ?? 0) > 0 && <span className="tag">tools:{r.tool_calls}</span>}
                      {r.warm && <span className="tag" title="使用了提前拨好的备用连接">热连接</span>}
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
