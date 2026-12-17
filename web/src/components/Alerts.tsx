import { useId, useState } from "react";
import type { AccountState, PoolAlert } from "../types";
import { Icon } from "./Icon";
import { Button } from "./ui";

const RANK: Record<PoolAlert["level"], number> = { critical: 0, warning: 1, info: 2 };

function AlertRow({ a, onShow }: { a: PoolAlert; onShow?: (s: AccountState) => void }) {
  return (
    <div className={`alert alert-${a.level}`}>
      <Icon name={a.level === "info" ? "info" : "alert"} size={16} />
      <div className="alert-text">
        <span className="alert-title">{a.title}</span>
        {a.detail && <span className="alert-detail">{a.detail}</span>}
      </div>
      {a.state && onShow && (
        <Button size="sm" variant="ghost" onClick={() => onShow(a.state!)}>
          查看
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
  const [open, setOpen] = useState(false);
  const listId = useId();
  if (alerts.length === 0) return null;
  const sorted = alerts.map((a, i) => ({ a, i })).sort((x, y) => RANK[x.a.level] - RANK[y.a.level] || x.i - y.i).map((x) => x.a);
  if (sorted.length === 1) {
    return (
      <div className="alerts" role="region" aria-label="账号池提醒">
        <AlertRow a={sorted[0]} onShow={onShow} />
      </div>
    );
  }
  const top = sorted[0];
  return (
    <div className={`alerts alerts-folded alert-${top.level}${open ? " open" : ""}`} role="region" aria-label="账号池提醒">
      <button type="button" className="alerts-summary" aria-expanded={open} aria-controls={listId} onClick={() => setOpen((v) => !v)}>
        <Icon name={top.level === "info" ? "info" : "alert"} size={16} />
        <span className="alerts-count">{sorted.length} 项需要关注</span>
        {!open && <span className="alerts-lead">{top.title}</span>}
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
