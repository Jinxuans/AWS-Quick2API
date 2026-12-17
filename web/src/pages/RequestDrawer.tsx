import { useCallback, useEffect, useState, type ReactNode } from "react";
import { useNavigate, useSearchParams } from "react-router-dom";
import { api, errMessage, ApiError } from "../api";
import { useApp } from "../store";
import {
  CLOSE_LABEL, PATH_LABEL, REASON_LABEL, RETRY_LABEL, STOP_LABEL, fmtBytes, fmtClock, fmtCompact, fmtElapsed, fmtLatency, fmtMs, fmtNum, shortAccountId, shortRef,
} from "../format";
import { Drawer } from "../components/Modal";
import { Button, ErrorLine, IconButton, Pill, copyText } from "../components/ui";
import { Highlight } from "../components/Highlight";
import { t } from "../i18n";
import { rich } from "../components/Rich";
import { useRequestLink } from "../requestLink";

/* ───────── wire types ───────── */

interface Block {
  type: string;
  chars?: number;
  bytes?: number;
  name?: string;
  id?: string;
  tool_use_id?: string;
  is_error?: boolean;
  text?: string;
  media?: Media[];
}
interface Media { kind?: string; name?: string; mime?: string; size?: number; stored?: boolean; digest?: string; url?: string; note?: string }
interface Ev {
  type: string;
  t?: number;
  [k: string]: unknown;
  blocks?: Block[];
  usage?: { input: number; cache_read: number; cache_write: number; output: number };
  /** The gateway's own count of the request, recorded for every key. */
  local?: { input: number; cache_read: number; cache_write: number; cache_write_1h?: number; output: number };
  /** The key was charged `local`, not `usage`. */
  billed_local?: boolean;
  /** A Messages API request's cache_control breakpoints: carried, and kept for billing. */
  cache_control?: { sent: number; used: number };
  error?: { code?: string; msg?: string };
}
interface Turn { req: string; t: number; model?: string; latency_ms?: number; attempts?: number; status?: string }
/** The inference key the request came with; revoked keeps only its id. */
interface RequestKey { id: string; name?: string; masked?: string; revoked?: boolean }
interface Detail {
  sid: string;
  file?: string;
  req?: string;
  session?: { protocol?: string; client?: string };
  key?: RequestKey;
  earlier_turns?: number;
  turns?: Turn[];
  events?: (Ev | string)[];
}
interface Content {
  system?: { text?: string; bytes?: number; sha?: string };
  messages?: { blocks?: Block[]; partial?: boolean }[];
}

const BLOCK_LABEL: Record<string, string> = { text: t("文本"), thinking: t("思考"), tool_use: t("工具调用"), tool_result: t("工具结果"), image: t("图片/文件") };
const MEDIA_NOTES: Record<string, string> = { too_large: t("超过 32 MB，未保存"), write_failed: t("写入失败，未保存"), not_available: t("只在历史里出现过，没有拿到原始内容") };
const CONTENT_HINTS: Record<string, string> = {
  admin_session_required: t("正文仅管理员登录后可见（API Key 无法查看）"),
  request_content_not_found: t("该请求未记录正文（errors 模式只记录失败请求，或已过保留期）"),
};
const DETAIL_ERRORS: Record<string, string> = {
  request_log_disabled: t("请求日志不可用。"),
  request_not_found: t("日志里没有这个请求：可能来自上次重启之前，或日志已过保留期。"),
};
const CACHE_MARKS_HINT =
  t("请求里的 cache_control 断点。带 0 个：断点没到网关，客户端没发或中转删了。带的比计费用的多：多出的在思考块、服务端工具块、对话中间的 system 消息或工具结果内部，网关不用；或和别的断点合并了（系统提示的几个块、相邻的文字块）。");
const INLINE_IMAGE = /^image\/(png|jpe?g|gif|webp)$/i;
const OPEN_LIMIT = 1200;

export function RequestDrawer({ id, onClose }: { id: string; onClose: () => void }) {
  return (
    <Drawer open={!!id} onClose={onClose} label={t("请求详情")} wide>
      {id && <Body key={id} id={id} onClose={onClose} />}
    </Drawer>
  );
}

function Body({ id, onClose }: { id: string; onClose: () => void }) {
  const { info, toast } = useApp();
  const link = useRequestLink();
  const nav = useNavigate();
  const [params] = useSearchParams();
  const focusMsg = params.has("msg") ? Number(params.get("msg")) : -1;
  const hl = params.get("hl") ?? "";
  // Scrolls the hit into view once the recorded text has loaded and mounted.
  const scrollToHit = useCallback((el: HTMLElement | null) => el?.scrollIntoView({ block: "center" }), []);
  const [detail, setDetail] = useState<Detail | null>(null);
  const [content, setContent] = useState<{ data?: Content; hint?: string } | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    const ac = new AbortController();
    setDetail(null);
    setContent(null);
    setError("");
    api<Detail>("/admin/requests/detail?id=" + encodeURIComponent(id), { signal: ac.signal }).then(setDetail, (e) => {
      if (e instanceof DOMException) return;
      setError(DETAIL_ERRORS[(e as ApiError).code] ?? t("读取失败：{msg}", { msg: errMessage(e) }));
    });
    if (info && info.request_log_content !== "off") {
      api<Content>("/admin/requests/content?id=" + encodeURIComponent(id), { signal: ac.signal }).then(
        (data) => setContent({ data }),
        (e: ApiError) => {
          if (e instanceof DOMException || e.unauthorized || e.code === "request_log_content_disabled") return;
          setContent({ hint: CONTENT_HINTS[e.code] ?? t("正文读取失败：{msg}", { msg: e.message }) });
        },
      );
    }
    return () => ac.abort();
  }, [id, info]);

  const events = (detail?.events ?? []).map((e) => (typeof e === "string" ? (JSON.parse(e) as Ev) : e));
  const start = events.find((e) => e.type === "turn_start");
  const end = events.find((e) => e.type === "turn_end");
  const t0 = start?.t ?? events[0]?.t ?? 0;

  const copyJSONL = async () => {
    if (!detail) return;
    const lines = [...(detail.session ? [detail.session] : []), ...(detail.events ?? [])].map((x) => (typeof x === "string" ? x : JSON.stringify(x)));
    toast((await copyText(lines.join("\n"))) ? t("已复制 {n} 行 JSONL", { n: lines.length }) : t("剪贴板不可用"), "ok");
  };

  const u = end?.usage;
  const l = end?.local;
  const str = (v: unknown) => (v === undefined || v === null || v === "" ? "-" : String(v));
  const kv: [string, ReactNode][] = detail
    ? [
        [t("请求状态"), end ? (end.status === "ok" ? <Pill tone="ok">ok</Pill> : <Pill tone="err">{str(end.status)}</Pill>) : <Pill tone="warn">{t("进行中")}</Pill>],
        ["HTTP", str(end?.http)],
        [t("请求模型"), str(start?.model)],
        [t("实际模型"), str(end?.served_model)],
        [t("模式 / 思考"), [start?.mode, start?.effort].filter(Boolean).join(" / ") || "-"],
        [t("总耗时"), end ? fmtElapsed(Number(end.latency_ms)) : "--"],
        [t("首字"), end?.ttft_ms ? fmtLatency(Number(end.ttft_ms)) : "--"],
        [t("尝试次数"), str(end?.attempts)],
        [t("结束 / 会话"), [STOP_LABEL[String(end?.stop)], CLOSE_LABEL[String(end?.close)]].filter(Boolean).join(" · ") || "-"],
        [t("上游 输入 / 缓存读 / 写"), u ? <span className="mono">{fmtCompact(u.input)} / <span className="cache-tok">{fmtCompact(u.cache_read)}</span> / {fmtCompact(u.cache_write)}</span> : "-"],
        [t("上游 输出"), u ? fmtCompact(u.output) : "-"],
        ...(l
          ? ([[
              end?.billed_local ? t("本地计数（计费）") : t("本地计数（未计费）"),
              <span className="mono" title={l.cache_write_1h ? t("缓存写入中 {n} 个按 1 小时缓存", { n: l.cache_write_1h }) : undefined}>
                {fmtCompact(l.input)} / <span className="cache-tok">{fmtCompact(l.cache_read)}</span> / {fmtCompact(l.cache_write)} · {t("输出 {n}", { n: fmtCompact(l.output) })}
              </span>,
            ]] as [string, ReactNode][])
          : []),
        ...(start?.cache_control
          ? ([[
              t("缓存断点"),
              <span title={CACHE_MARKS_HINT}>{t("请求带 {sent} 个 · 计费用 {used} 个", { sent: fmtNum(start.cache_control.sent), used: fmtNum(start.cache_control.used) })}</span>,
            ]] as [string, ReactNode][])
          : []),
        [t("协议"), [detail.session?.protocol, start?.stream ? "SSE" : ""].filter(Boolean).join(" · ") || "-"],
        [t("客户端"), str(detail.session?.client)],
        ["API Key", keyLabel(detail.key)],
      ]
    : [];

  const msgs = content?.data?.messages ?? [];
  const turnCount = (detail?.turns?.length ?? 0) + (detail?.earlier_turns ?? 0);
  let msgIndex = 0;

  return (
    <>
      <div className="drawer-head">
        <div className="min0">
          <h2 className="t-section">{t("请求详情")}</h2>
          <p className="cell-sub mono truncate" title={id}>{id}</p>
        </div>
        <div className="btn-row">
          <Button size="sm" icon="copy" disabled={!detail} onClick={() => void copyJSONL()}>{t("复制 JSONL")}</Button>
          <Button size="sm" icon="terminal" onClick={() => { onClose(); nav("/logs?logq=" + encodeURIComponent(id)); }}>{t("运行日志")}</Button>
          <IconButton icon="x" label={t("关闭")} onClick={onClose} />
        </div>
      </div>
      <div className="drawer-body">
        {error && <ErrorLine>{error}</ErrorLine>}
        {!detail && !error && <div className="skeleton" style={{ height: 220 }} />}
        {detail && (
          <>
            <dl className="req-summary">
              {kv.map(([k, v]) => (
                <div key={k}><dt>{k}</dt><dd>{v}</dd></div>
              ))}
            </dl>
            {end?.error && (
              <div className="error-line" role="alert">
                <span><strong>{end.error.code}</strong>{end.error.msg ? ` · ${end.error.msg}` : ""}</span>
              </div>
            )}

            <section>
              <h3 className="section-title">{t("处理过程")}</h3>
              {content?.hint && <p className="field-hint">{content.hint}</p>}
              {content?.data?.system?.text && (
                <details className="cb">
                  <summary className="cb-head"><span className="cb-type">{t("系统提示词")}</span><span className="cb-meta">{[fmtBytes(content.data.system.bytes ?? 0), content.data.system.sha ? "sha " + content.data.system.sha : ""].filter(Boolean).join(" · ")}</span></summary>
                  <pre className="cb-text">{content.data.system.text}</pre>
                </details>
              )}
              <div className="timeline">
                {events.length === 0 && <p className="field-hint">{t("没有事件。")}</p>}
                {events.filter((e) => e.type !== "session").map((e, i) => {
                  const view = describeEvent(e);
                  const ms = Math.max(0, (e.t ?? 0) - t0);
                  const pos = e.type === "message" ? msgIndex++ : -1;
                  const m = pos >= 0 ? msgs[pos] : undefined;
                  const focused = pos >= 0 && pos === focusMsg;
                  return (
                    <div key={i}>
                      <div className={"tl-row" + (focused ? " is-focus" : "")}>
                        <span className="tl-time mono">{t0 ? "+" + (ms > 0 ? fmtLatency(ms) : "0ms") : ""}</span>
                        <span className={`tl-type ${view.cls}`}>{view.label}</span>
                        <span className="tl-text">{view.body}</span>
                      </div>
                      {m?.blocks?.length ? (
                        <div className={"tl-content" + (focused ? " is-focus" : "")} ref={focused ? scrollToHit : undefined}>
                          {m.blocks.map((b, j) => <ContentBlock key={j} b={b} partial={!!m.partial} hl={hl} />)}
                        </div>
                      ) : null}
                    </div>
                  );
                })}
              </div>
            </section>

            {(detail.turns?.length ?? 0) > 0 && (
              <section>
                <h3 className="section-title">{t("所在会话")} <span className="mono t-muted" title={detail.file}>{turnCount === 1 ? t("{sid} · 1 个请求", { sid: detail.sid }) : t("{sid} · {n} 个请求", { sid: detail.sid, n: fmtNum(turnCount) })}</span></h3>
                {detail.earlier_turns ? <p className="field-hint">{detail.earlier_turns === 1 ? t("更早的 1 个请求未列出") : t("更早的 {n} 个请求未列出", { n: fmtNum(detail.earlier_turns) })}</p> : null}
                <div className="table-wrap">
                  <table className="data">
                    <thead><tr><th>{t("时间")}</th><th>{t("请求 ID")}</th><th>{t("模型")}</th><th className="num">{t("耗时")}</th><th className="num">{t("尝试")}</th><th>{t("请求状态")}</th></tr></thead>
                    <tbody>
                      {detail.turns!.map((turn) => (
                        <tr key={turn.req} className={`row-link${turn.req === id ? " is-selected" : ""}`} tabIndex={0} onClick={() => link.open(turn.req)}
                          onKeyDown={(e) => { if (e.key === "Enter") link.open(turn.req); }}>
                          <td className="mono">{fmtClock(Math.floor(turn.t / 1000))}</td>
                          <td className="mono" title={turn.req}>{shortRef(turn.req)}</td>
                          <td className="mono">{turn.model ?? "-"}</td>
                          <td className="num mono">{turn.status ? fmtElapsed(turn.latency_ms) : "--"}</td>
                          <td className="num mono">{turn.attempts ?? "-"}</td>
                          <td>{!turn.status ? <Pill tone="warn">{t("进行中")}</Pill> : turn.status === "ok" ? <Pill tone="ok">ok</Pill> : <Pill tone="err">{turn.status}</Pill>}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </section>
            )}
          </>
        )}
      </div>
    </>
  );
}

function keyLabel(k?: RequestKey): ReactNode {
  if (!k) return "-";
  if (k.revoked) return <span className="mono" title={t("这个 Key 已吊销，只剩编号")}>#{k.id} <span className="t-muted">{t("已吊销")}</span></span>;
  return <>{k.name ? `${k.name} · ` : ""}<span className="mono">{k.masked} <span className="t-muted">#{k.id}</span></span></>;
}

/* ───────── timeline text ───────── */

function describeBlocks(blocks: Block[] = []): ReactNode {
  if (blocks.length === 0) return t("（空）");
  return blocks.map((b, i) => {
    const sep = i > 0 ? t("，") : "";
    switch (b.type) {
      case "text": return <span key={i}>{sep}{t("文本 {n} 字", { n: fmtNum(b.chars) })}</span>;
      case "thinking": return <span key={i}>{sep}{t("思考 {n} 字", { n: fmtNum(b.chars) })}</span>;
      case "tool_use": return <span key={i}>{sep}{rich(t("调用 {name} {id} 参数 {size}"), { name: <span className="mono t-strong">{b.name}</span>, id: <span className="tag" title={b.id}>{shortRef(b.id ?? "")}</span>, size: fmtBytes(b.bytes ?? 0) })}</span>;
      case "tool_result": return <span key={i}>{sep}{rich(t("工具结果 {id} {size}"), { id: <span className="tag" title={b.tool_use_id}>{shortRef(b.tool_use_id ?? "")}</span>, size: fmtBytes(b.bytes ?? 0) })}{b.is_error && <> <Pill tone="err">{t("出错")}</Pill></>}</span>;
      default: return <span key={i}>{sep}{b.type}</span>;
    }
  });
}

function describeEvent(e: Ev): { label: string; cls: string; body: ReactNode } {
  const s = (k: string) => (e[k] === undefined || e[k] === null ? "" : String(e[k]));
  switch (e.type) {
    case "turn_start":
      return {
        label: t("开始"), cls: "",
        body: <><span className="mono t-strong">{s("model")}</span>{e.mode ? ` · ${s("mode")}${e.effort ? " / " + s("effort") : ""}` : ""} · {e.stream ? t("流式") : t("非流式")} · {t("历史 {n} 条", { n: fmtNum(Number(e.msgs)) })} · {t("工具 {n} 个", { n: fmtNum(Number(e.tools)) })}{e.images ? ` · ${t("图片 {n} 张", { n: fmtNum(Number(e.images)) })}` : ""}</>,
      };
    case "message":
      return { label: e.role === "assistant" ? t("回复") : t("输入"), cls: "", body: describeBlocks(e.blocks) };
    case "attempt": {
      const legacyWarm = /(^|\s)warm_spare(\s|$)/.test(s("detail"));
      const detail = s("detail").replace(/(^|\s)warm_spare(?=\s|$)/g, " ").trim();
      const spare = Number(e.spare_age_ms);
      return {
        label: t("尝试"),
        cls: ["reuse", "reattach", "branch"].includes(s("path")) ? "ok" : "",
        body: (
          <>
            {rich(t("#{n} 账号 {account}"), { n: s("n"), account: <span className="mono" title={s("account")}>{shortAccountId(s("account"))}</span> })}
            {e.sticky ? <> <span className="tag">{t("粘性")}</span></> : null}
            {e.path ? ` · ${PATH_LABEL[s("path")] ?? s("path")}` : ""}
            {e.reason ? ` · ${detail ? t("{reason}（{detail}）", { reason: REASON_LABEL[s("reason")] ?? s("reason"), detail }) : (REASON_LABEL[s("reason")] ?? s("reason"))}` : ""}
            {e.warm || legacyWarm ? <> <span className="tag" title={spare > 0 ? t("使用了提前拨好的备用连接，省掉拨号；取用时它已就绪 {ms}", { ms: fmtMs(spare) }) : t("使用了提前拨好的备用连接，省掉拨号")}>{spare > 0 ? t("热连接 · 已就绪 {ms}", { ms: fmtMs(spare) }) : t("热连接")}</span></> : null}
            {e.imported ? ` · ${t("导入 {n} 条", { n: fmtNum(Number(e.imported)) })}` : ""}
            {e.thread ? <> <span className="tag" title={t("云端会话 thread={id}", { id: s("thread") })}>thread {shortRef(s("thread"))}</span></> : null}
          </>
        ),
      };
    }
    case "attempt_end": {
      if (e.ok) return { label: t("尝试成功"), cls: "ok", body: <>#{s("n")}{e.frames ? ` · ${t("发送 {n} 帧", { n: fmtNum(Number(e.frames)) })}` : ""}</> };
      return {
        label: t("失败"), cls: e.retry ? "warn" : "err",
        body: <>#{s("n")} <span className="mono t-strong">{e.error?.code || "error"}</span>{e.error?.msg ? ` ${e.error.msg}` : ""}{e.retry ? <> → <strong>{RETRY_LABEL[s("retry")] ?? s("retry")}</strong></> : null}</>,
      };
    }
    case "turn_end":
      return {
        label: t("结束"), cls: e.status === "ok" ? "ok" : "err",
        body: <><span className="mono t-strong">{s("status")}</span> · HTTP {s("http") || "-"}{e.stop ? ` · ${STOP_LABEL[s("stop")] ?? s("stop")}` : ""}{e.close ? ` · ${CLOSE_LABEL[s("close")] ?? s("close")}` : ""}</>,
      };
    default:
      return { label: e.type, cls: "", body: null };
  }
}

/* ───────── recorded content ───────── */

function MediaItem({ m }: { m: Media }) {
  const [gone, setGone] = useState(false);
  const isFile = m.kind === "file";
  const label = (
    <>
      <span className="cb-type">{isFile ? t("文件") : t("图片")}</span>
      {m.name && <span className="mono t-strong"> {m.name}</span>}
      <span className="cb-meta"> {[m.mime, m.size ? fmtBytes(m.size) : ""].filter(Boolean).join(" · ")}</span>
    </>
  );
  if (m.stored && m.digest) {
    const src = "/admin/requests/media?digest=" + encodeURIComponent(m.digest);
    const download = <a href={src + (m.name ? "&name=" + encodeURIComponent(m.name) : "")} download>{t("下载")}</a>;
    if (!isFile && INLINE_IMAGE.test(m.mime ?? "") && !gone) {
      return (
        <figure className="cb-media">
          <a href={src} target="_blank" rel="noopener"><img className="cb-img" src={src} alt={m.name || t("图片")} loading="lazy" onError={() => setGone(true)} /></a>
          <figcaption>{label}</figcaption>
        </figure>
      );
    }
    // A declared picture whose bytes are something else is stored as what
    // they are and only downloads, so its preview fails.
    if (gone) return <div className="cb-media">{label} {download} <span className="cb-meta">{t("（无法预览：已过期，或内容不是图片）")}</span></div>;
    return <div className="cb-media">{label} {download}</div>;
  }
  if (m.url && /^https?:\/\//i.test(m.url)) {
    return <div className="cb-media">{label} <a href={m.url} target="_blank" rel="noopener noreferrer" title={m.url}>{t("来源链接")}</a></div>;
  }
  return <div className="cb-media">{label} <span className="cb-meta">{t("（{note}）", { note: MEDIA_NOTES[m.note ?? ""] ?? t("未保存") })}</span></div>;
}

// Request text is untrusted and the console runs with the admin session:
// everything below is rendered as text by React, never as markup.
function ContentBlock({ b, partial, hl }: { b: Block; partial: boolean; hl: string }) {
  const media = b.media ?? [];
  if (b.type === "image" && media.length) return <div className="cb">{media.map((m, i) => <MediaItem key={i} m={m} />)}</div>;
  const text = b.text ?? "";
  // A block holding the searched text opens, however long it is.
  const hasHit = hl !== "" && text.toLowerCase().includes(hl.toLowerCase());
  const open = hasHit || (b.type !== "thinking" && text.length <= OPEN_LIMIT);
  return (
    <details className={`cb cb-${b.type}`} open={open}>
      <summary className="cb-head">
        <span className="cb-type">{BLOCK_LABEL[b.type] ?? b.type}</span>
        {b.type === "tool_use" && b.name && <span className="mono t-strong"> {b.name}</span>}
        {b.id && <span className="tag" title={b.id}>{shortRef(b.id)}</span>}
        {b.tool_use_id && <span className="tag" title={b.tool_use_id}>{shortRef(b.tool_use_id)}</span>}
        <span className="cb-meta"> {fmtBytes(b.bytes ?? 0)}</span>
        {b.is_error && <Pill tone="err">{t("出错")}</Pill>}
        {partial && <Pill tone="warn">{t("未完成")}</Pill>}
        {!open && <span className="cb-preview"> {text.slice(0, 120).replace(/\s+/g, " ")}</span>}
      </summary>
      <pre className="cb-text">{text ? <Highlight text={text} term={hl} /> : t("（空）")}</pre>
      {media.length > 0 && <div className="cb-media-list">{media.map((m, i) => <MediaItem key={i} m={m} />)}</div>}
    </details>
  );
}
