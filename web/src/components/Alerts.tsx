import { useState } from "react";
import type { AccountState, PoolAlert } from "../types";
import { Icon } from "./Icon";
import { Button } from "./ui";

const VISIBLE = 3;

/** The pool's own warnings, most severe first. `onShow` filters the account table to the alert's state. */
export function Alerts({ alerts, onShow }: { alerts: PoolAlert[]; onShow?: (s: AccountState) => void }) {
  const [all, setAll] = useState(false);
  if (alerts.length === 0) return null;
  const shown = all ? alerts : alerts.slice(0, VISIBLE);
  const hidden = alerts.length - shown.length;
  return (
    <div className="alerts" role="region" aria-label="账号池提醒">
      {shown.map((a) => (
        <div key={a.id} className={`alert alert-${a.level}`}>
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
      ))}
      {alerts.length > VISIBLE && (
        <button type="button" className="alerts-more" aria-expanded={all} onClick={() => setAll((v) => !v)}>
          {all ? "收起" : `另有 ${hidden} 条提醒`}
        </button>
      )}
    </div>
  );
}
