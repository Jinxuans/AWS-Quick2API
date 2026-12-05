import { useEffect, useState, type SyntheticEvent } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { ApiError, api, errMessage, isAbort } from "../api";
import { useApp } from "../store";
import type { SearchHit, SearchResponse } from "../types";
import { fmtDateTime, fmtNum, sessionHue } from "../format";
import { useRequestLink } from "../requestLink";
import { Icon } from "../components/Icon";
import { Button, Empty, ErrorLine, Pill } from "../components/ui";

const SCOPES = [
  { value: "", label: "输入和回复" },
  { value: "input", label: "只搜输入" },
  { value: "reply", label: "只搜回复" },
];
const RANGES = [
  { value: "", label: "保留期内全部" },
  { value: "1", label: "最近 1 小时" },
  { value: "24", label: "最近 24 小时" },
  { value: "72", label: "最近 3 天" },
  { value: "168", label: "最近 7 天" },
];
const BLOCK_LABEL: Record<string, string> = { text: "文本", thinking: "思考", tool_use: "工具调用", tool_result: "工具结果" };

/** Full-text search over the recorded conversation text. The URL holds the search, so a result list can be linked. */
export function ContentSearch() {
  const { info } = useApp();
  const link = useRequestLink();
  const [params, setParams] = useSearchParams();
  const sq = params.get("sq") ?? "";
  const scope = params.get("scope") ?? "";
  const range = params.get("range") ?? "";

  const [draft, setDraft] = useState(sq);
  const [result, setResult] = useState<SearchResponse | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const [nonce, setNonce] = useState(0);

  useEffect(() => setDraft(sq), [sq]);

  const contentOff = !!info && info.request_log_content === "off";

  useEffect(() => {
    if (!sq || contentOff) {
      setResult(null);
      setError("");
      return;
    }
    const ac = new AbortController();
    const query = new URLSearchParams({ q: sq });
    if (scope) query.set("scope", scope);
    if (range) query.set("since", String(Math.floor(Date.now() / 1000) - Number(range) * 3600));
    setLoading(true);
    setError("");
    api<SearchResponse>("/admin/requests/search?" + query.toString(), { signal: ac.signal }).then(
      (r) => {
        setResult(r);
        setLoading(false);
      },
      (e) => {
        if (isAbort(e)) return;
        setResult(null);
        setLoading(false);
        setError(e instanceof ApiError && e.code === "search_busy" ? "其他搜索正在进行，稍后再试。" : errMessage(e));
      },
    );
    return () => ac.abort();
  }, [sq, scope, range, contentOff, nonce]);

  const patch = (next: Record<string, string>) =>
    setParams((prev) => {
      const n = new URLSearchParams(prev);
      for (const [k, v] of Object.entries(next)) {
        if (v) n.set(k, v);
        else n.delete(k);
      }
      return n;
    }, { replace: true });

  const submit = (e: SyntheticEvent) => {
    e.preventDefault();
    const q = draft.trim();
    if (!q) return;
    if (q === sq) setNonce((n) => n + 1);
    else patch({ sq: q });
  };

  if (info && !info.request_log) {
    return (
      <section className="card">
        <Empty title="请求日志未开启">在 config.yaml 里把 <span className="mono">request_log</span> 设为 true，并把 <span className="mono">request_log_content</span> 设为 errors 或 all，才会记录能搜索的对话正文。<br /><Link to="/settings">去设置</Link></Empty>
      </section>
    );
  }
  if (contentOff) {
    return (
      <section className="card">
        <Empty title="对话正文记录未开启">
          搜索只能搜已经记录下来的正文。在设置里把 <span className="mono">request_log_content</span> 改成 <span className="mono">errors</span>（只记失败请求）或 <span className="mono">all</span>（记全部），之后的对话才能被搜到。<br />
          开启后提示词、回复、工具参数和结果会原样写入日志目录，不截断、不脱敏，其中的密钥也会被记下。<br />
          <Link to="/settings">去设置</Link>
        </Empty>
      </section>
    );
  }

  const days = result?.content_days ?? info?.request_log_content_days;

  return (
    <section className="card table-card" aria-label="搜索对话内容">
      <form className="toolbar search-form" onSubmit={submit} role="search">
        <div className="search search-wide">
          <Icon name="search" size={15} />
          <input type="search" name="q" value={draft} maxLength={200} onChange={(e) => setDraft(e.target.value)} placeholder="搜索对话里的文字，例如报错信息、函数名、一句话" aria-label="搜索对话内容" spellCheck={false} autoFocus />
        </div>
        <select className="select sm" name="scope" value={scope} onChange={(e) => patch({ scope: e.target.value })} aria-label="搜索范围">
          {SCOPES.map((s) => <option key={s.value} value={s.value}>{s.label}</option>)}
        </select>
        <select className="select sm" name="range" value={range} onChange={(e) => patch({ range: e.target.value })} aria-label="时间范围">
          {RANGES.map((s) => <option key={s.value} value={s.value}>{s.label}</option>)}
        </select>
        <Button type="submit" variant="primary" icon="search" loading={loading} disabled={!draft.trim()}>搜索</Button>
      </form>

      {info?.request_log_content === "errors" && (
        <p className="search-note">当前只记录失败请求的正文，成功的对话搜不到。在设置里把 <span className="mono">request_log_content</span> 改成 all 才会记录全部。</p>
      )}

      {error && <div className="card-body"><ErrorLine onRetry={() => setNonce((n) => n + 1)}>{error}</ErrorLine></div>}

      {!sq && !error && (
        <Empty title="搜索已记录的对话正文">
          不区分大小写，按字面匹配，不搜系统提示词。{days ? `正文保留 ${days} 天，更早的已删除。` : ""}
        </Empty>
      )}

      {sq && loading && !result && <div className="skeleton-rows">{Array.from({ length: 5 }, (_, i) => <div key={i} className="skeleton" />)}</div>}

      {result && (
        <>
          <div className="search-summary" role="status">
            <span>
              {result.hits.length === 0 ? "没有找到" : `${fmtNum(result.hits.length)} 处`}
              <strong className="mono"> {result.q}</strong>
            </span>
            <span className="t-caption">{coverage(result)}</span>
          </div>
          {result.truncated && <p className={`search-note${result.truncated === "hits" ? "" : " warn"}`}>{truncatedNote(result)}</p>}
          {result.hits.length === 0 ? (
            <Empty title="没有匹配的对话">
              换个关键词，或放宽时间范围和搜索范围。{days ? `正文只保留 ${days} 天。` : ""}
            </Empty>
          ) : (
            <ul className={`hits${loading ? " is-loading" : ""}`}>
              {result.hits.map((h) => (
                <li key={`${h.req}-${h.message}-${h.block}`}>
                  <HitRow hit={h} q={result.q} canOpen={link.enabled && h.detail} onOpen={() => link.open(h.req, { message: h.message, highlight: result.q })} />
                </li>
              ))}
            </ul>
          )}
        </>
      )}
    </section>
  );
}

function coverage(r: SearchResponse): string {
  const scanned = r.truncated === "" ? `搜了全部 ${fmtNum(r.total_files)} 个会话文件` : `搜了最近的 ${fmtNum(r.scanned_files)} / ${fmtNum(r.total_files)} 个会话文件`;
  return `${scanned} · ${r.elapsed_ms}ms`;
}

function truncatedNote(r: SearchResponse): string {
  switch (r.truncated) {
    case "hits":
      return `只显示最新的 ${fmtNum(r.hits.length)} 处，更早的对话里可能还有。换更具体的关键词，或缩小时间范围。`;
    case "files":
      return `会话文件太多，一次只搜最近的 ${fmtNum(r.scanned_files)} 个（共 ${fmtNum(r.total_files)} 个）。缩小时间范围再搜。`;
    case "bytes":
      return `正文太多，一次只搜最近的 ${fmtNum(r.scanned_files)} 个文件。缩小时间范围再搜。`;
    default:
      return `搜索超时，只搜了最近的 ${fmtNum(r.scanned_files)} / ${fmtNum(r.total_files)} 个文件，结果不完整。缩小时间范围再搜。`;
  }
}

function HitRow({ hit, q, canOpen, onOpen }: { hit: SearchHit; q: string; canOpen: boolean; onOpen: () => void }) {
  const kind = hit.block_type === "tool_use" && hit.name ? `${BLOCK_LABEL.tool_use} · ${hit.name}` : (BLOCK_LABEL[hit.block_type] ?? hit.block_type);
  const body = (
    <>
      <span className="hit-meta">
        <span className="mono hit-time">{fmtDateTime(Math.floor(hit.t / 1000))}</span>
        <Pill tone={hit.reply ? "info" : "muted"}>{hit.reply ? "回复" : "输入"}</Pill>
        <span className="tag">{kind}</span>
        {hit.partial && <Pill tone="warn">未完成</Pill>}
        <span className="sess-chip" style={{ ["--sess-h" as string]: sessionHue(hit.sid) }} title={`会话 ${hit.sid}`}>{hit.sid.slice(-6)}</span>
        {hit.count > 1 && <span className="t-caption mono">×{hit.count}</span>}
      </span>
      <span className="hit-text" aria-label={`${hit.before}${hit.match}${hit.after}`}>
        {hit.before}<mark>{hit.match}</mark>{hit.after}
      </span>
      {!canOpen && <span className="t-caption">这个请求的元数据已过期，只能看到这段文字。</span>}
    </>
  );
  return canOpen ? (
    <button type="button" className="hit" title={`查看请求 ${hit.req}，定位到这段文字（搜索：${q}）`} onClick={onOpen}>{body}</button>
  ) : (
    <div className="hit is-static">{body}</div>
  );
}
