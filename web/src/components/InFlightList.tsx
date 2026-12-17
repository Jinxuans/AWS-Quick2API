import { useEffect, useState } from "react";
import type { InFlightResponse } from "../types";
import { fmtRunning, shortAccountId, shortRef } from "../format";
import { t } from "../i18n";
import { useRequestLink } from "../requestLink";
import { SessionChip } from "./RequestsTable";

const SHOWN = 10;
/** A request running longer than this is drawn in the warning colour. */
const SLOW_MS = 120_000;

/**
 * Requests the gateway is serving right now, above the history list. `fetchedAt` is the local
 * time the list arrived: each row's clock is the server's `elapsed_ms` plus what passed since.
 */
export function InFlightList({ data, fetchedAt, onSession }: { data: InFlightResponse; fetchedAt: number; onSession?: (id: string) => void }) {
  const link = useRequestLink();
  const [now, setNow] = useState(() => Date.now());

  useEffect(() => {
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [fetchedAt]);

  const rows = data.in_flight.slice(0, SHOWN);
  const more = Math.max(data.total, data.in_flight.length) - rows.length;
  const sinceFetch = Math.max(0, now - fetchedAt);

  return (
    <section className="card inflight" aria-label={t("进行中的请求")}>
      <div className="inflight-head">
        <h2 className="section-title">{t("进行中 · {n}", { n: Math.max(data.total, data.in_flight.length) })}</h2>
      </div>
      <ul className="inflight-list">
        {rows.map((r) => {
          const ms = r.elapsed_ms + sinceFetch;
          const slow = ms >= SLOW_MS;
          const clickable = link.enabled && !!r.id;
          const open = () => link.open(r.id, r.session_id || undefined);
          return (
            <li
              key={r.id}
              className={`inflight-row${slow ? " is-slow" : ""}${clickable ? " is-link" : ""}`}
              tabIndex={clickable ? 0 : undefined}
              title={clickable ? t("查看请求详情") : undefined}
              onClick={clickable ? open : undefined}
              onKeyDown={clickable ? (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); open(); } } : undefined}
            >
              <span className={`inflight-time mono${slow ? " t-warn" : ""}`} title={slow ? t("已运行超过 2 分钟，可能卡住了") : undefined}>{fmtRunning(ms)}</span>
              <span className="inflight-id mono" title={r.id}>{shortRef(r.id)}</span>
              <span className="inflight-model mono truncate">{r.model}</span>
              <span className="inflight-account truncate" title={r.account_id}>{r.account_id ? shortAccountId(r.account_id) : "-"}</span>
              {r.session_id && <SessionChip id={r.session_id} onSession={onSession} />}
              <span className="tag">{r.stream ? "SSE" : t("非流式")}</span>
            </li>
          );
        })}
      </ul>
      {more > 0 && <p className="inflight-more">{t("还有 {n} 个", { n: more })}</p>}
    </section>
  );
}
