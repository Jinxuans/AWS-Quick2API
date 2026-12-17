import { useRef, useState } from "react";
import type { HourlyBucket } from "../types";
import { fmtCompact, fmtHourMinute, fmtNum } from "../format";
import { Segmented } from "./ui";
import { t } from "../i18n";

type Mode = "requests" | "tokens";
const W = 640, H = 200, PL = 40, PR = 8, PT = 14, PB = 24;

const bucketTokens = (d: HourlyBucket) => d.input_tokens + d.cache_read_tokens + d.cache_write_tokens + d.output_tokens;

/** 24 hourly bars, requests or tokens. Errors stack on top of requests; cache reads under tokens. */
export function HourlyChart({ data }: { data: HourlyBucket[] }) {
  const [mode, setMode] = useState<Mode>("requests");
  const [hover, setHover] = useState<{ i: number; x: number; y: number } | null>(null);
  const wrap = useRef<HTMLDivElement>(null);

  const plotW = W - PL - PR;
  const plotH = H - PT - PB;
  const step = plotW / Math.max(1, data.length);
  const barW = Math.max(6, Math.min(18, step * 0.58));
  const val = (d: HourlyBucket) => (mode === "requests" ? d.requests : bucketTokens(d));
  const max = Math.max(1, ...data.map(val));
  const fmt = mode === "requests" ? fmtNum : fmtCompact;
  const empty = data.every((d) => val(d) === 0);

  const tip = hover ? data[hover.i] : null;

  return (
    <div className="card chart-card">
      <div className="card-head">
        <div>
          <h2 className="card-title">{t("24 小时流量")}</h2>
          <p className="card-desc">{mode === "requests" ? t("按小时的请求数，红色为失败请求") : t("按小时的 Token，浅色为缓存读取")}</p>
        </div>
        <Segmented
          label={t("图表指标")}
          value={mode}
          onChange={setMode}
          options={[
            { value: "requests", label: t("请求") },
            { value: "tokens", label: "Token" },
          ]}
        />
      </div>
      <div className="chart-wrap" ref={wrap}>
        {data.length === 0 || empty ? (
          <div className="empty"><p className="empty-title">{t("最近 24 小时没有请求")}</p></div>
        ) : (
          <svg viewBox={`0 0 ${W} ${H}`} role="img" aria-label={t("24 小时流量柱状图")} className="chart">
            {[0, 0.5, 1].map((f) => {
              const y = PT + plotH * (1 - f);
              return (
                <g key={f}>
                  <line x1={PL} x2={W - PR} y1={y} y2={y} stroke="var(--border)" strokeDasharray={f ? "2 4" : undefined} />
                  <text x={PL - 6} y={y + 3.5} textAnchor="end" className="chart-axis">{f === 0 ? "0" : fmt(Math.round(max * f))}</text>
                </g>
              );
            })}
            {data.map((d, i) => {
              const slot = PL + i * step;
              const x = slot + (step - barW) / 2;
              const total = (val(d) / max) * plotH;
              const err = mode === "requests" && d.errors > 0 ? Math.max(2, (d.errors / max) * plotH) : 0;
              const cache = mode === "tokens" && d.cache_read_tokens > 0 ? (d.cache_read_tokens / Math.max(1, bucketTokens(d))) * total : 0;
              const top = PT + plotH - total;
              return (
                <g key={d.hour_unix}>
                  {val(d) > 0 && (
                    <>
                      <rect x={x} y={top + err} width={barW} height={Math.max(0, total - err - cache)} rx="2" fill="var(--primary)" />
                      {err > 0 && <rect x={x} y={top} width={barW} height={err} rx="2" fill="var(--viz-err)" />}
                      {cache > 0 && <rect x={x} y={top + total - cache} width={barW} height={cache} rx="2" fill="var(--viz-cache)" opacity="0.7" />}
                    </>
                  )}
                  {(i % 4 === 0 || i === data.length - 1) && (
                    <text x={slot + step / 2} y={H - 6} textAnchor="middle" className="chart-axis">{fmtHourMinute(d.hour_unix)}</text>
                  )}
                  <rect
                    x={slot} y={PT} width={step} height={plotH} fill="transparent"
                    onMouseMove={(e) => {
                      const r = wrap.current!.getBoundingClientRect();
                      setHover({ i, x: e.clientX - r.left, y: e.clientY - r.top });
                    }}
                    onMouseLeave={() => setHover(null)}
                  />
                </g>
              );
            })}
          </svg>
        )}
        {tip && hover && (
          <div className="chart-tip" style={{ left: Math.min(hover.x + 12, (wrap.current?.clientWidth ?? 400) - 200), top: Math.max(0, hover.y - 64) }}>
            <strong>{fmtHourMinute(tip.hour_unix)}</strong>
            <span>
              {tip.errors > 0
                ? t("请求 {n} · 失败 {err}", { n: fmtNum(tip.requests), err: fmtNum(tip.errors) })
                : t("请求 {n}", { n: fmtNum(tip.requests) })}
            </span>
            <span>{t("Token {n}（缓存读 {cache}）", { n: fmtCompact(bucketTokens(tip)), cache: fmtCompact(tip.cache_read_tokens) })}</span>
          </div>
        )}
      </div>
    </div>
  );
}
