import { useMemo, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { api } from "../api";
import { useApp, usePoll } from "../store";
import type { Metrics } from "../types";
import { t } from "../i18n";
import { RequestsTable } from "../components/RequestsTable";
import { Button, Empty, ErrorLine, SearchInput, Segmented } from "../components/ui";
import { ContentSearch } from "./ContentSearch";

type Mode = "recent" | "search";

export function Requests() {
  const { info } = useApp();
  const [params, setParams] = useSearchParams();
  const mode: Mode = params.get("mode") === "search" ? "search" : "recent";
  const setMode = (m: Mode) =>
    setParams((prev) => {
      const n = new URLSearchParams(prev);
      if (m === "search") n.set("mode", "search");
      else n.delete("mode");
      return n;
    }, { replace: true });

  const metrics = usePoll((signal) => api<Metrics>("/admin/metrics", { signal }), [], { enabled: mode === "recent" });
  const m = metrics.data;
  const [model, setModel] = useState("");
  const [status, setStatus] = useState<"" | "ok" | "err">("");
  const [session, setSession] = useState("");
  const [q, setQ] = useState("");

  const rows = useMemo(() => {
    const text = q.trim().toLowerCase();
    return (m?.recent ?? []).filter(
      (r) =>
        (!model || r.model === model) &&
        (status === "" || (status === "ok") === (r.status === "ok")) &&
        (!session || r.session_id === session) &&
        (!text || [r.id, r.account_id, r.session_id, r.model, r.served_model].some((f) => (f ?? "").toLowerCase().includes(text))),
    );
  }, [m, model, status, session, q]);

  const logOn = !!info?.request_log;
  const filtering = !!(model || status || session || q);

  const head = (
    <div className="page-head">
      <p className="page-sub">
        {mode === "search"
          ? t("在已记录的对话正文里搜索，点击结果打开对应请求并定位到那段文字。")
          : !m
            ? "\u00a0"
            : logOn
              ? t("最新 {n} 条请求（重启后保留，重置统计后清空）。点击一行查看处理过程和所在会话；点击会话标签只看该会话的请求。", { n: m.recent.length })
              : t("最新 {n} 条请求（重启后保留，重置统计后清空）。请求日志不可用，所以无法查看处理过程和会话记录。", { n: m.recent.length })}
      </p>
      <Segmented
        label={t("请求记录视图")}
        value={mode}
        onChange={setMode}
        options={[
          { value: "recent", label: t("近期请求") },
          { value: "search", label: t("搜索对话内容") },
        ]}
      />
    </div>
  );

  if (mode === "search") {
    return (
      <>
        {head}
        <ContentSearch />
      </>
    );
  }

  if (!m) {
    return (
      <>
        {head}
        {metrics.error ? <ErrorLine onRetry={metrics.reload}>{metrics.error}</ErrorLine> : <div className="skeleton" style={{ height: 320 }} />}
      </>
    );
  }

  return (
    <>
      {head}
      <section className="card table-card" aria-label={t("请求记录")}>
        <div className="toolbar">
          <SearchInput value={q} onChange={setQ} placeholder={t("搜索请求 ID、账号、会话、模型")} label={t("搜索请求")} />
          <select className="select sm" name="model" value={model} onChange={(e) => setModel(e.target.value)} aria-label={t("按模型筛选")}>
            <option value="">{t("全部模型")}</option>
            {m.by_model.map((x) => <option key={x.model} value={x.model}>{x.model}</option>)}
          </select>
          <select className="select sm" name="status" value={status} onChange={(e) => setStatus(e.target.value as "" | "ok" | "err")} aria-label={t("按请求状态筛选")}>
            <option value="">{t("全部状态")}</option>
            <option value="ok">{t("成功")}</option>
            <option value="err">{t("失败")}</option>
          </select>
          {session && (
            <span className="filter-chip">
              {t("会话")} <span className="mono">{session.slice(-6)}</span>
              <button type="button" aria-label={t("取消会话筛选")} onClick={() => setSession("")}>×</button>
            </span>
          )}
          {filtering && <Button size="sm" variant="ghost" onClick={() => { setModel(""); setStatus(""); setSession(""); setQ(""); }}>{t("清除筛选")}</Button>}
          <span className="toolbar-meta">{t("{shown} / {total} 条", { shown: rows.length, total: m.recent.length })}</span>
        </div>
        {rows.length === 0 ? <Empty title={filtering ? t("无匹配的请求记录") : t("还没有请求")} /> : <RequestsTable rows={rows} detailed onSession={setSession} />}
      </section>
    </>
  );
}
