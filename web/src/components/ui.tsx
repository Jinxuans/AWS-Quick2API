import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ButtonHTMLAttributes,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import type { AccountState } from "../types";
import { STATE_HINT, STATE_LABEL } from "../format";
import { Icon, type IconName } from "./Icon";
import { t } from "../i18n";

/* ───────── buttons ───────── */

type Variant = "primary" | "secondary" | "ghost" | "danger" | "danger-ghost";

interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: Variant;
  size?: "sm" | "md";
  icon?: IconName;
  loading?: boolean;
}

export function Button({ variant = "secondary", size = "md", icon, loading, children, className, disabled, ...rest }: ButtonProps) {
  return (
    <button
      type="button"
      {...rest}
      disabled={disabled || loading}
      aria-busy={loading || undefined}
      className={`btn btn-${variant} btn-${size}${loading ? " is-loading" : ""}${className ? " " + className : ""}`}
    >
      {loading ? <span className="spinner" aria-hidden="true" /> : icon ? <Icon name={icon} size={size === "sm" ? 14 : 16} /> : null}
      {children}
    </button>
  );
}

export function IconButton({ icon, label, size = 16, className, ...rest }: { icon: IconName; label: string; size?: number } & ButtonHTMLAttributes<HTMLButtonElement>) {
  return (
    <button type="button" aria-label={label} title={label} {...rest} className={`icon-btn${className ? " " + className : ""}`}>
      <Icon name={icon} size={size} />
    </button>
  );
}

/* ───────── badges ───────── */

export function Pill({ tone = "muted", dot, children, title }: { tone?: "ok" | "warn" | "err" | "muted" | "info"; dot?: boolean; children: ReactNode; title?: string }) {
  return (
    <span className={`pill pill-${tone}`} title={title}>
      {dot && <span className="pill-dot" />}
      {children}
    </span>
  );
}

export function StateBadge({ state, label, title }: { state: AccountState; label?: string; title?: string }) {
  return (
    <span className="state-badge" title={title ?? STATE_HINT[state]}>
      <span className="state-dot" style={{ background: `var(--st-${state})` }} />
      {label ?? STATE_LABEL[state]}
    </span>
  );
}

/* ───────── meters ───────── */

export function Meter({ value, label, tone }: { value: number; label: string; tone?: "ok" | "warn" | "err" | "muted" }) {
  const v = Math.max(0, Math.min(100, value));
  const t = tone ?? (v >= 95 ? "err" : v >= 80 ? "warn" : "ok");
  return (
    <div className="meter" role="meter" aria-valuenow={v} aria-valuemin={0} aria-valuemax={100} aria-label={label}>
      <div className={`meter-fill meter-${t}`} style={{ width: `${v}%` }} />
    </div>
  );
}

/* ───────── form pieces ───────── */

export function Segmented<T extends string>({ value, options, onChange, label }: { value: T; options: { value: T; label: ReactNode; title?: string }[]; onChange: (v: T) => void; label: string }) {
  return (
    <div className="segmented" role="group" aria-label={label}>
      {options.map((o) => (
        <button key={o.value} type="button" className={o.value === value ? "active" : ""} aria-pressed={o.value === value} title={o.title} onClick={() => onChange(o.value)}>
          {o.label}
        </button>
      ))}
    </div>
  );
}

/** A checkbox with a 32px hit area around the 16px box, so it is easy to tap and still compact in a table. */
export function Checkbox({ checked, indeterminate, onChange, label, disabled, name }: { checked: boolean; indeterminate?: boolean; onChange: () => void; label: string; disabled?: boolean; name?: string }) {
  const ref = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (ref.current) ref.current.indeterminate = !!indeterminate;
  }, [indeterminate]);
  return (
    <label className="cbx">
      <input ref={ref} className="cbx-input" type="checkbox" name={name} aria-label={label} checked={checked} disabled={disabled} onChange={onChange} />
      <span className="cbx-box" aria-hidden="true" />
    </label>
  );
}

export function Field({ label, hint, children, htmlFor }: { label: string; hint?: ReactNode; children: ReactNode; htmlFor?: string }) {
  return (
    <div className="field">
      <label className="field-label" htmlFor={htmlFor}>{label}</label>
      {children}
      {hint && <p className="field-hint">{hint}</p>}
    </div>
  );
}

export function SearchInput({ value, onChange, placeholder, label }: { value: string; onChange: (v: string) => void; placeholder: string; label: string }) {
  return (
    <div className="search">
      <Icon name="search" size={15} />
      <input type="search" name="search" value={value} onChange={(e) => onChange(e.target.value)} placeholder={placeholder} aria-label={label} spellCheck={false} />
    </div>
  );
}

/* ───────── states ───────── */

export function Empty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="empty">
      <p className="empty-title">{title}</p>
      {children && <div className="empty-body">{children}</div>}
    </div>
  );
}

export function ErrorLine({ children, onRetry }: { children: ReactNode; onRetry?: () => void }) {
  return (
    <div className="error-line" role="alert">
      <Icon name="alert" size={15} />
      <span>{children}</span>
      {onRetry && <Button size="sm" variant="ghost" onClick={onRetry}>{t("重试")}</Button>}
    </div>
  );
}

/* ───────── menu (portal, so tables never clip it) ───────── */

export interface MenuItem {
  label: string;
  icon?: IconName;
  onSelect: () => void;
  danger?: boolean;
  disabled?: boolean;
  divider?: boolean;
  /** Renders as a checkbox item. */
  checked?: boolean;
  /** Leave the menu open after choosing, for toggles. */
  keepOpen?: boolean;
}

export function Menu({ items, trigger, align = "end", label }: { items: MenuItem[]; trigger: (props: { onClick: () => void; "aria-expanded": boolean; "aria-haspopup": "menu" }) => ReactNode; align?: "start" | "end"; label: string }) {
  const [open, setOpen] = useState(false);
  const anchor = useRef<HTMLSpanElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null);

  useLayoutEffect(() => {
    if (!open || !anchor.current || !panel.current) return;
    const a = anchor.current.getBoundingClientRect();
    const p = panel.current.getBoundingClientRect();
    let left = align === "end" ? a.right - p.width : a.left;
    left = Math.max(8, Math.min(left, window.innerWidth - p.width - 8));
    let top = a.bottom + 4;
    if (top + p.height > window.innerHeight - 8) top = Math.max(8, a.top - p.height - 4);
    setPos({ top, left });
  }, [open, align]);

  useEffect(() => {
    if (!open) return;
    const close = () => setOpen(false);
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") close();
    };
    const onDown = (e: MouseEvent) => {
      if (!panel.current?.contains(e.target as Node) && !anchor.current?.contains(e.target as Node)) close();
    };
    document.addEventListener("keydown", onKey);
    document.addEventListener("mousedown", onDown);
    window.addEventListener("scroll", close, true);
    window.addEventListener("resize", close);
    panel.current?.querySelector<HTMLButtonElement>("button:not(:disabled)")?.focus();
    return () => {
      document.removeEventListener("keydown", onKey);
      document.removeEventListener("mousedown", onDown);
      window.removeEventListener("scroll", close, true);
      window.removeEventListener("resize", close);
    };
  }, [open]);

  return (
    <span className="menu-anchor" ref={anchor}>
      {trigger({
        onClick: () => {
          setPos(null);
          setOpen((o) => !o);
        },
        "aria-expanded": open,
        "aria-haspopup": "menu",
      })}
      {open &&
        createPortal(
          <div ref={panel} className="menu" role="menu" aria-label={label} style={{ top: pos?.top ?? -9999, left: pos?.left ?? -9999, visibility: pos ? "visible" : "hidden" }}>
            {items.map((it, i) =>
              it.divider ? (
                <div key={i} className="menu-divider" role="separator" />
              ) : (
                <button
                  key={i}
                  type="button"
                  role={it.checked === undefined ? "menuitem" : "menuitemcheckbox"}
                  aria-checked={it.checked}
                  className={`menu-item${it.danger ? " danger" : ""}`}
                  disabled={it.disabled}
                  onClick={() => {
                    if (!it.keepOpen) setOpen(false);
                    it.onSelect();
                  }}
                >
                  {it.checked !== undefined ? <span className="menu-check">{it.checked && <Icon name="check" size={15} />}</span> : it.icon && <Icon name={it.icon} size={15} />}
                  {it.label}
                </button>
              ),
            )}
          </div>,
          document.body,
        )}
    </span>
  );
}

/* ───────── small helpers ───────── */

export function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = useState(value);
  useEffect(() => {
    const t = setTimeout(() => setV(value), ms);
    return () => clearTimeout(t);
  }, [value, ms]);
  return v;
}

/** Tracks a CSS media query, e.g. "(max-width: 640px)". */
export function useMediaQuery(query: string): boolean {
  const [match, setMatch] = useState(() => window.matchMedia(query).matches);
  useEffect(() => {
    const mq = window.matchMedia(query);
    const on = () => setMatch(mq.matches);
    on();
    mq.addEventListener("change", on);
    return () => mq.removeEventListener("change", on);
  }, [query]);
  return match;
}

export function useNow(intervalMs = 1000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), intervalMs);
    return () => clearInterval(id);
  }, [intervalMs]);
  return now;
}

export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}
