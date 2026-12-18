import { useId, useState } from "react";
import type { AccountState, PoolAlert, PoolSummary } from "../types";
import { useApp } from "../store";
import { STATE_LABEL } from "../format";
import { Icon } from "./Icon";
import { Button } from "./ui";
import { t } from "../i18n";

const RANK: Record<PoolAlert["level"], number> = { critical: 0, warning: 1, info: 2 };

const BLOCKED_ORDER: AccountState[] = ["monthly_quota", "session_quota", "rate_limited", "subscription_expired", "auth"];
// formatIn on the server: "2026-12-18 03:42 UTC+08:00".
const SERVER_TIME = /\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC[+-]\d{2}:\d{2}/;

/**
 * The server writes each alert as a Chinese sentence with its numbers baked in. The id says which
 * alert it is, so the client rebuilds the sentence in the current language from the count and the
 * pool summary, and shows the server's own text for any id it does not know.
 */
function localize(a: PoolAlert, summary: PoolSummary | null): { title: string; detail?: string } {
  const n = a.count;
  const time = a.detail?.match(SERVER_TIME)?.[0];
  if (a.id.startsWith("served_model_drift")) {
    return {
      title: t("模型路由漂移：{mode}", { mode: a.mode ?? "" }),
      detail: t("最近 {turns} 轮的多数模型是 {recent}，24 小时多数是 {majority}", { turns: n, recent: a.recent_model ?? "", majority: a.majority_model ?? "" }),
    };
  }
  switch (a.id) {
    case "pool_empty_config":
      return { title: t("还没有账号"), detail: t("用「添加账号」登录或导入账号") };
    case "pool_empty": {
      const parts = summary ? BLOCKED_ORDER.filter((s) => summary.states[s] > 0).map((s) => `${STATE_LABEL[s]} ${summary.states[s]}`) : [];
      return { title: t("没有可用账号"), detail: parts.length ? parts.join(" · ") : a.detail };
    }
    case "pool_low": {
      const live = summary ? summary.total - summary.states.disabled : 0;
      const avail = summary?.states.available ?? 0;
      const ok = live > 0 && avail === n;
      return { title: t("可用账号偏低"), detail: ok ? t("{live} 个账号中只有 {avail} 个可用（{pct}%）", { live, avail, pct: Math.floor((avail * 100) / live) }) : a.detail };
    }
    case "quota_exhausted":
      return {
        title: n === 1 ? t("1 个账号月度配额已用尽") : t("{n} 个账号月度配额已用尽", { n }),
        detail: time ? t("最早 {time} 恢复", { time }) : a.detail,
      };
    case "auth_attention":
      return { title: n === 1 ? t("1 个账号需要重新登录") : t("{n} 个账号需要重新登录", { n }), detail: a.detail };
    case "subscription_expired":
      return { title: n === 1 ? t("1 个账号试用/订阅已过期") : t("{n} 个账号试用/订阅已过期", { n }), detail: a.detail };
    case "refresh_expiring":
      return { title: n === 1 ? t("1 个账号的刷新令牌 72 小时内到期") : t("{n} 个账号的刷新令牌 72 小时内到期", { n }), detail: a.detail };
    case "trial_ending":
      return {
        title: n === 1 ? t("1 个账号的免费试用 7 天内到期") : t("{n} 个账号的免费试用 7 天内到期", { n }),
        detail: time ? t("最早 {time} 到期，到期后不再有额度，月度重置也不恢复", { time }) : a.detail,
      };
    case "preload_misses":
      return { title: n === 1 ? t("1 个账号首轮技能装载经常落空") : t("{n} 个账号首轮技能装载经常落空", { n }), detail: a.detail };
    default:
      return { title: a.title, detail: a.detail };
  }
}

function AlertRow({ a, onShow }: { a: PoolAlert; onShow?: (s: AccountState) => void }) {
  const { summary } = useApp();
  const text = localize(a, summary);
  return (
    <div className={`alert alert-${a.level}`}>
      <Icon name={a.level === "info" ? "info" : "alert"} size={16} />
      <div className="alert-text">
        <span className="alert-title">{text.title}</span>
        {text.detail && <span className="alert-detail">{text.detail}</span>}
      </div>
      {a.state && onShow && (
        <Button size="sm" variant="ghost" onClick={() => onShow(a.state!)}>
          {t("查看")}
        </Button>
      )}
    </div>
  );
}

/**
 * The pool's own warnings, most severe first. One alert renders as a plain row; several collapse
 * into a single summary row (count + the most severe title) that expands to the full list.
 * `onShow` filters the account table to the alert's state.
 */
export function Alerts({ alerts, onShow }: { alerts: PoolAlert[]; onShow?: (s: AccountState) => void }) {
  const { summary } = useApp();
  const [open, setOpen] = useState(false);
  const listId = useId();
  if (alerts.length === 0) return null;
  const sorted = alerts.map((a, i) => ({ a, i })).sort((x, y) => RANK[x.a.level] - RANK[y.a.level] || x.i - y.i).map((x) => x.a);
  if (sorted.length === 1) {
    return (
      <div className="alerts" role="region" aria-label={t("账号池提醒")}>
        <AlertRow a={sorted[0]} onShow={onShow} />
      </div>
    );
  }
  const top = sorted[0];
  return (
    <div className={`alerts alerts-folded alert-${top.level}${open ? " open" : ""}`} role="region" aria-label={t("账号池提醒")}>
      <button type="button" className="alerts-summary" aria-expanded={open} aria-controls={listId} onClick={() => setOpen((v) => !v)}>
        <Icon name={top.level === "info" ? "info" : "alert"} size={16} />
        <span className="alerts-count">{t("{n} 项需要关注", { n: sorted.length })}</span>
        {!open && <span className="alerts-lead">{localize(top, summary).title}</span>}
        <Icon name="chevronDown" size={14} className="alerts-chev" />
      </button>
      {open && (
        <div className="alerts-list" id={listId}>
          {sorted.map((a) => (
            <AlertRow key={a.id} a={a} onShow={onShow} />
          ))}
        </div>
      )}
    </div>
  );
}
