import { Fragment, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { api, errMessage } from "../api";
import { useApp } from "../store";
import type { LogEntry, LogPage } from "../types";
import { fmtISOClock } from "../format";
import { t } from "../i18n";
import { useRequestLink } from "../requestLink";
import { Button, Empty, Segmented, SearchInput, copyText } from "../components/ui";

const LEVELS = [
  { value: "all", label: t("全部") },
  { value: "info", label: "INFO" },
  { value: "warn", label: "WARN" },
  { value: "error", label: "ERROR" },
] as const;
type Level = (typeof LEVELS)[number]["value"];
const CAP = 1000;

/** Append entries not already held. Overlapping polls and the initial load can return the same lines; the list key is seq, so it must stay unique. */
function mergeEntries(cur: LogEntry[], incoming: LogEntry[]): LogEntry[] {
  const seen = new Set(cur.map((e) => e.seq));
  const fresh = incoming.filter((e) => !seen.has(e.seq) && seen.add(e.seq));
  return fresh.length ? [...cur, ...fresh].slice(-CAP) : cur;
}

export function Logs() {
  const { tick, toast, confirm } = useApp();
  const link = useRequestLink();
  const [entries, setEntries] = useState<LogEntry[]>([]);
  const [tags, setTags] = useState<string[]>([]);
  const [buffered, setBuffered] = useState(0);
  const [level, setLevel] = useState<Level>("all");
  const [tag, setTag] = useState("all");
  // The request drawer links here with the request id as the search.
  const [params] = useSearchParams();
  const [search, setSearch] = useState(params.get("logq") ?? "");
  const [paused, setPaused] = useState(false);
  const [autoscroll, setAutoscroll] = useState(true);
  const [error, setError] = useState("");
  const latest = useRef(0);
  const viewer = useRef<HTMLDivElement>(null);

  const load = async (full: boolean) => {
    try {
      const p = new URLSearchParams({ limit: "500" });
      if (!full && latest.current > 0) p.set("since", String(latest.current));
      const page = await api<LogPage>("/admin/logs?" + p.toString());
      setError("");
      setEntries((cur) => mergeEntries(full ? [] : cur, page.entries));
      latest.current = page.latest_seq || latest.current;
      setBuffered(page.total_buffered);
      setTags(page.tags ?? []);
    } catch (e) {
      if (!(e instanceof Error && "unauthorized" in e)) setError(errMessage(e));
    }
  };

  useEffect(() => { void load(true); }, []);
  useEffect(() => { if (!paused && tick > 0) void load(false); /* eslint-disable-next-line react-hooks/exhaustive-deps */ }, [tick]);

  const shown = useMemo(() => {
    const q = search.trim().toLowerCase();
    return entries.filter((e) => (level === "all" || e.level === level) && (tag === "all" || e.tag === tag) && (!q || e.message.toLowerCase().includes(q) || e.tag.toLowerCase().includes(q)));
  }, [entries, level, tag, search]);

  useEffect(() => {
    if (autoscroll && viewer.current) viewer.current.scrollTop = viewer.current.scrollHeight;
  }, [shown, autoscroll]);

  const clear = async () => {
    if (!(await confirm({ title: t("清空运行日志"), body: t("清空内存里的日志缓冲，不影响磁盘上的请求日志。"), confirmLabel: t("清空"), danger: true }))) return;
    try {
      await api("/admin/logs/clear", { method: "POST" });
      setEntries([]);
      toast(t("日志已清空"));
    } catch (e) {
      toast(errMessage(e), "err");
    }
  };

  const copy = async () => {
    const text = shown.map((e) => `#${e.seq} ${e.time} ${e.level} [${e.tag}] ${e.message}`).join("\n");
    toast((await copyText(text)) ? (shown.length === 1 ? t("已复制 1 行") : t("已复制 {n} 行", { n: shown.length })) : t("剪贴板不可用，请手动复制"), "ok");
  };

  const errors = entries.filter((e) => e.level === "error").length;

  return (
    <>
      <div className="page-head">
        <p className="page-sub">{errors > 0
          ? t("内存缓冲最近 {cap} 条 · 当前缓冲 {buffered} 条，显示 {shown} 条 · {errors} 条错误 · 已自动脱敏 Token 与代理凭据", { cap: CAP, buffered, shown: shown.length, errors })
          : t("内存缓冲最近 {cap} 条 · 当前缓冲 {buffered} 条，显示 {shown} 条 · 已自动脱敏 Token 与代理凭据", { cap: CAP, buffered, shown: shown.length })}</p>
        <div className="btn-row">
          <Button icon={paused ? "play" : "pause"} onClick={() => setPaused((p) => !p)}>{paused ? t("继续跟踪") : t("暂停跟踪")}</Button>
          <Button icon="copy" onClick={() => void copy()}>{t("复制")}</Button>
          <a className="btn btn-secondary btn-md" href="/admin/logs/export" download>{t("导出")}</a>
          <Button variant="danger-ghost" icon="trash" onClick={() => void clear()}>{t("清空")}</Button>
        </div>
      </div>

      <section className="card table-card">
        <div className="toolbar">
          <Segmented label={t("日志级别")} value={level} onChange={setLevel} options={LEVELS.map((l) => ({ value: l.value, label: l.label }))} />
          <select className="select sm" name="tag" value={tag} onChange={(e) => setTag(e.target.value)} aria-label={t("模块")}>
            <option value="all">{t("全部模块")}</option>
            {tags.map((name) => <option key={name} value={name}>{name}</option>)}
          </select>
          <SearchInput value={search} onChange={setSearch} placeholder={t("搜索日志或请求 ID")} label={t("搜索日志")} />
          <label className="check"><input type="checkbox" name="autoscroll" checked={autoscroll} onChange={(e) => setAutoscroll(e.target.checked)} />{t("自动滚动")}</label>
        </div>
        {error && <div className="card-body"><div className="error-line" role="alert">{error}</div></div>}
        <div className="logview" ref={viewer} role="log" aria-live="off" tabIndex={0}>
          {shown.length === 0 ? <Empty title={t("没有符合条件的日志")} /> : shown.map((e) => (
            <div key={e.seq} className={`logrow lvl-${e.level}`}>
              <span className="log-seq">#{e.seq}</span>
              <span className="log-time">{fmtISOClock(e.time)}</span>
              <span className={`log-lvl ${e.level}`}>{e.level}</span>
              <span className="log-tag" title={e.tag}>[{e.tag}]</span>
              <span className="log-msg">{linkify(e.message, link.enabled, link.open)}</span>
            </div>
          ))}
        </div>
      </section>
    </>
  );
}

/** Log lines name their request as req=<id>; make the id open its detail. */
function linkify(message: string, enabled: boolean, open: (id: string) => void) {
  if (!enabled) return message;
  const parts = message.split(/\breq=([A-Za-z0-9_-]+)/);
  return parts.map((p, i) =>
    i % 2 === 1 ? (
      <Fragment key={i}>req=<button type="button" className="req-link" onClick={() => open(p)}>{p}</button></Fragment>
    ) : (
      <Fragment key={i}>{p}</Fragment>
    ),
  );
}
