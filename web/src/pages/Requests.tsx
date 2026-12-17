import { useCallback, useEffect, useRef, useState } from "react";
import { api, ApiError, errMessage, isAbort } from "../api";
import { useApp, usePoll } from "../store";
import type { InFlightResponse, Metrics, RequestRecord, RequestsPage } from "../types";
import { t } from "../i18n";
import { InFlightList } from "../components/InFlightList";
import { RequestsTable } from "../components/RequestsTable";
import { Button, Empty, ErrorLine, SearchInput } from "../components/ui";

const PAGE_SIZE = 50;
const SEARCH_DEBOUNCE_MS = 300;
const INFLIGHT_POLL_MS = 3000;

type StatusFilter = "" | "ok" | "err" | "interrupted";

interface Filters {
  model: string;
  status: StatusFilter;
  session: string;
  q: string;
}

/** What the list holds for one filter set. `older` is true once a page beyond the newest one was appended. */
interface Loaded {
  key: string;
  entries: RequestRecord[];
  cursor: string;
  scanLimited: boolean;
  retentionDays: number;
  older: boolean;
}

function filterKey(f: Filters): string {
  return JSON.stringify([f.model, f.status, f.session, f.q]);
}

function pagePath(f: Filters, cursor = ""): string {
  const p = new URLSearchParams({ limit: String(PAGE_SIZE) });
  if (f.model) p.set("model", f.model);
  if (f.status) p.set("status", f.status);
  if (f.session) p.set("session", f.session);
  if (f.q) p.set("q", f.q);
  if (cursor) p.set("cursor", cursor);
  return `/admin/requests?${p.toString()}`;
}

const recordKey = (r: RequestRecord) => `${r.id}|${r.timestamp}`;

/** Appends `more` after `base`, skipping records `base` already holds. */
function appendUnique(base: RequestRecord[], more: RequestRecord[]): RequestRecord[] {
  const seen = new Set(base.map(recordKey));
  return base.concat(more.filter((r) => !seen.has(recordKey(r))));
}

/**
 * Folds the newest page into a list that may already hold older pages: records of the page win,
 * the rest stay, newest first. Nothing else about the list changes, so filters and scroll are untouched.
 */
function mergeNewest(prev: Loaded, p: RequestsPage): Loaded {
  if (!prev.older) return { ...prev, entries: appendUnique([], p.entries), cursor: p.next_cursor, scanLimited: p.scan_limited, retentionDays: p.retention_days };
  const fresh = new Set(p.entries.map((r) => r.id));
  const entries = [...p.entries, ...prev.entries.filter((r) => !fresh.has(r.id))].sort((a, b) => b.timestamp - a.timestamp);
  return { ...prev, entries };
}

export function Requests() {
  const { info, tick } = useApp();
  const metrics = usePoll((signal) => api<Metrics>("/admin/metrics", { signal }), []);
  const [model, setModel] = useState("");
  const [status, setStatus] = useState<StatusFilter>("");
  const [session, setSession] = useState("");
  const [qInput, setQInput] = useState("");
  const [q, setQ] = useState("");

  // The search box answers at once; the server is asked only after typing pauses.
  useEffect(() => {
    const id = window.setTimeout(() => setQ(qInput.trim()), SEARCH_DEBOUNCE_MS);
    return () => window.clearTimeout(id);
  }, [qInput]);

  const filters: Filters = { model, status, session, q };
  const key = filterKey(filters);

  const [data, setData] = useState<Loaded | null>(null);
  const [error, setError] = useState("");
  const [manual, setManual] = useState(0);
  const [moreBusy, setMoreBusy] = useState(false);
  const [moreError, setMoreError] = useState("");
  // A list that belongs to other filters is not shown: the page reads as loading until the new first page arrives.
  const cur = data && data.key === key ? data : null;
  const older = !!cur?.older;

  // The newest page: loaded on filter change and on every refresh tick, but only while nothing beyond it is loaded,
  // so a poll never reshuffles rows the reader has scrolled to.
  useEffect(() => {
    if (older) return;
    const ac = new AbortController();
    api<RequestsPage>(pagePath({ model, status, session, q }), { signal: ac.signal }).then(
      (p) => {
        setError("");
        setMoreError("");
        setData((prev) =>
          prev && prev.key === key && prev.older
            ? prev
            : { key, entries: appendUnique([], p.entries), cursor: p.next_cursor, scanLimited: p.scan_limited, retentionDays: p.retention_days, older: false },
        );
      },
      (e) => {
        if (isAbort(e) || (e && e.unauthorized)) return;
        setError(errMessage(e));
      },
    );
    return () => ac.abort();
    // key stands for model/status/session/q.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, tick, manual, older]);

  // Requests being served now. Polled while the page is visible; a failed poll keeps the last list.
  const [inflight, setInflight] = useState<{ data: InFlightResponse; at: number } | null>(null);
  const seenIds = useRef<Set<string>>(new Set());
  // Called when a request leaves the in-flight list: it has just been written to the history.
  const refreshNewest = async () => {
    try {
      const p = await api<RequestsPage>(pagePath({ model, status, session, q }));
      setData((prev) => (prev && prev.key === key ? mergeNewest(prev, p) : prev));
    } catch {
      // The regular refresh will bring the page in; there is nothing to show for a miss here.
    }
  };
  const refreshNewestRef = useRef(refreshNewest);
  refreshNewestRef.current = refreshNewest;

  useEffect(() => {
    let timer = 0;
    let ac: AbortController | null = null;
    const poll = async () => {
      ac?.abort();
      const mine = new AbortController();
      ac = mine;
      try {
        const r = await api<InFlightResponse>("/admin/requests/inflight", { signal: mine.signal });
        const ids = new Set(r.in_flight.map((x) => x.id));
        const finished = [...seenIds.current].some((id) => !ids.has(id));
        seenIds.current = ids;
        setInflight({ data: r, at: Date.now() });
        if (finished) void refreshNewestRef.current();
      } catch {
        // Aborted, signed out or unreachable: the list stays as it was.
      }
    };
    const stop = () => {
      window.clearInterval(timer);
      timer = 0;
      ac?.abort();
    };
    const start = () => {
      stop();
      void poll();
      timer = window.setInterval(() => void poll(), INFLIGHT_POLL_MS);
    };
    const onVisibility = () => (document.visibilityState === "visible" ? start() : stop());
    if (document.visibilityState === "visible") start();
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      stop();
    };
  }, []);

  const loadOlder = useCallback(async () => {
    if (!cur || !cur.cursor || moreBusy) return;
    const from = cur;
    setMoreBusy(true);
    setMoreError("");
    try {
      const p = await api<RequestsPage>(pagePath({ model, status, session, q }, from.cursor));
      setData((prev) =>
        prev && prev.key === from.key
          ? { ...prev, entries: appendUnique(prev.entries, p.entries), cursor: p.next_cursor, scanLimited: p.scan_limited, retentionDays: p.retention_days, older: true }
          : prev,
      );
    } catch (e) {
      if (!(e instanceof ApiError && e.unauthorized)) setMoreError(errMessage(e));
    } finally {
      setMoreBusy(false);
    }
  }, [cur, moreBusy, model, status, session, q]);

  const m = metrics.data;
  const modelOptions = (m?.by_model ?? []).map((x) => x.model);
  if (model && !modelOptions.includes(model)) modelOptions.push(model);

  const logOn = !!info?.request_log;
  const filtering = !!(model || status || session || qInput.trim());
  const rows = cur?.entries ?? [];

  const head = (
    <div className="page-head">
      <p className="page-sub">
        {!cur
          ? "\u00a0"
          : logOn
            ? t("已加载 {n} 条请求，历史保留 {days} 天（重置统计不影响）。点击一行查看处理过程和所在会话；点击会话标签只看该会话的请求。", { n: rows.length, days: cur.retentionDays })
            : t("已加载 {n} 条请求，历史保留 {days} 天（重置统计不影响）。请求日志不可用，所以无法查看处理过程和会话记录。", { n: rows.length, days: cur.retentionDays })}
      </p>
    </div>
  );

  let body;
  if (!cur) {
    body = error ? <ErrorLine onRetry={() => setManual((n) => n + 1)}>{error}</ErrorLine> : <div className="skeleton" style={{ height: 320 }} />;
  } else {
    body = (
      <>
        {error && <ErrorLine onRetry={() => setManual((n) => n + 1)}>{error}</ErrorLine>}
        {rows.length === 0 ? <Empty title={filtering ? t("无匹配的请求记录") : t("还没有请求")} /> : <RequestsTable rows={rows} detailed onSession={setSession} />}
        {moreError && <ErrorLine onRetry={loadOlder}>{moreError}</ErrorLine>}
        {cur.cursor ? (
          <div className="pager">
            {cur.scanLimited && <span className="t-muted">{t("本次扫描已到上限，更早的记录里可能还有匹配项。")}</span>}
            <Button size="sm" loading={moreBusy} onClick={loadOlder}>{cur.scanLimited ? t("继续搜索") : t("加载更早的请求")}</Button>
          </div>
        ) : (
          rows.length > 0 && (
            <div className="pager">
              <span className="t-muted">{t("已到最早的记录")}</span>
            </div>
          )
        )}
      </>
    );
  }

  return (
    <>
      {head}
      {inflight && inflight.data.in_flight.length > 0 && <InFlightList data={inflight.data} fetchedAt={inflight.at} onSession={setSession} />}
      <section className="card table-card" aria-label={t("请求记录")}>
        <div className="toolbar">
          <SearchInput value={qInput} onChange={setQInput} placeholder={t("搜索请求 ID、账号、会话、模型")} label={t("搜索请求")} />
          <select className="select sm" name="model" value={model} onChange={(e) => setModel(e.target.value)} aria-label={t("按模型筛选")}>
            <option value="">{t("全部模型")}</option>
            {modelOptions.map((x) => <option key={x} value={x}>{x}</option>)}
          </select>
          <select className="select sm" name="status" value={status} onChange={(e) => setStatus(e.target.value as StatusFilter)} aria-label={t("按请求状态筛选")}>
            <option value="">{t("全部状态")}</option>
            <option value="ok">{t("成功")}</option>
            <option value="err">{t("失败")}</option>
            <option value="interrupted">{t("中断")}</option>
          </select>
          {session && (
            <span className="filter-chip">
              {t("会话")} <span className="mono">{session.slice(-6)}</span>
              <button type="button" aria-label={t("取消会话筛选")} onClick={() => setSession("")}>×</button>
            </span>
          )}
          {filtering && <Button size="sm" variant="ghost" onClick={() => { setModel(""); setStatus(""); setSession(""); setQInput(""); setQ(""); }}>{t("清除筛选")}</Button>}
        </div>
        {body}
      </section>
    </>
  );
}
