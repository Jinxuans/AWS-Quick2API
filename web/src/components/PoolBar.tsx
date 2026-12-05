import type { AccountState, PoolSummary } from "../types";
import { STATE_HINT, STATE_LABEL, STATE_ORDER, fmtNum } from "../format";

interface Props {
  summary: PoolSummary;
  /** States currently filtered to; empty means all. */
  selected?: AccountState[];
  onToggle?: (s: AccountState) => void;
  compact?: boolean;
}

/** The pool at a glance: one segment per state, its width the real count. Each segment filters the table when onToggle is given. */
export function PoolBar({ summary, selected = [], onToggle, compact }: Props) {
  const total = summary.total || 1;
  const active = selected.length > 0;
  const items = STATE_ORDER.map((s) => ({ s, n: summary.states[s] ?? 0 }));
  const label = (s: AccountState, n: number) => `${STATE_LABEL[s]}：${fmtNum(n)} 个（${((n / total) * 100).toFixed(n / total < 0.1 ? 1 : 0)}%）· ${STATE_HINT[s]}`;

  return (
    <div className={`poolbar${compact ? " compact" : ""}`}>
      <div className="poolbar-track" role="img" aria-label={items.filter((i) => i.n > 0).map((i) => `${STATE_LABEL[i.s]} ${i.n}`).join("，")}>
        {summary.total === 0 && <div className="poolbar-empty" />}
        {items
          .filter((i) => i.n > 0)
          .map(({ s, n }) => {
            const dim = active && !selected.includes(s);
            const style = { flexGrow: n, background: `var(--st-${s})` };
            const cls = `poolbar-seg${dim ? " dim" : ""}`;
            return onToggle ? (
              <button key={s} type="button" className={cls} style={style} title={label(s, n)} aria-pressed={selected.includes(s)} aria-label={label(s, n)} onClick={() => onToggle(s)} />
            ) : (
              <div key={s} className={cls} style={style} title={label(s, n)} />
            );
          })}
      </div>
      <ul className="poolbar-legend">
        {items.map(({ s, n }) => {
          const dim = active && !selected.includes(s);
          const body = (
            <>
              <span className="state-dot" style={{ background: `var(--st-${s})` }} />
              <span className="legend-label">{STATE_LABEL[s]}</span>
              <span className="legend-count">{fmtNum(n)}</span>
            </>
          );
          return (
            <li key={s} className={n === 0 ? "zero" : ""}>
              {onToggle ? (
                <button type="button" className={`legend-item${dim ? " dim" : ""}${selected.includes(s) ? " on" : ""}`} aria-pressed={selected.includes(s)} title={label(s, n)} onClick={() => onToggle(s)}>
                  {body}
                </button>
              ) : (
                <span className="legend-item" title={label(s, n)}>{body}</span>
              )}
            </li>
          );
        })}
      </ul>
    </div>
  );
}
