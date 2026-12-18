import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { api, ApiError, errMessage, isAbort, setUnauthorizedHandler } from "./api";
import type { PoolSummary, StatusInfo, UpdateInfo } from "./types";
import { Modal } from "./components/Modal";
import { Button } from "./components/ui";
import { t } from "./i18n";

/* ───────── theme ───────── */

export type ThemePref = "auto" | "light" | "dark";
const THEME_KEY = "q2a_theme";

function readThemePref(): ThemePref {
  const v = localStorage.getItem(THEME_KEY);
  return v === "dark" || v === "light" ? v : "auto";
}

function applyTheme(pref: ThemePref) {
  const dark = pref === "dark" || (pref === "auto" && matchMedia("(prefers-color-scheme: dark)").matches);
  document.documentElement.setAttribute("data-theme", dark ? "dark" : "light");
}

/* ───────── toasts and confirmations ───────── */

interface Toast {
  id: number;
  text: string;
  kind: "ok" | "err";
}

export interface ConfirmOptions {
  title: string;
  body?: ReactNode;
  confirmLabel?: string;
  danger?: boolean;
}

interface Ctx {
  theme: ThemePref;
  setTheme: (t: ThemePref) => void;
  toast: (text: string, kind?: "ok" | "err") => void;
  confirm: (o: ConfirmOptions) => Promise<boolean>;
  auth: "checking" | "out" | "in";
  authNote: string;
  signedIn: () => void;
  signOut: () => Promise<void>;
  autoRefresh: boolean;
  setAutoRefresh: (v: boolean) => void;
  tick: number;
  refresh: () => void;
  info: StatusInfo | null;
  reloadInfo: () => void;
  summary: PoolSummary | null;
  summaryError: string;
  reloadSummary: () => void;
  update: UpdateInfo | null;
  checkUpdate: (opts?: { force?: boolean; quiet?: boolean }) => Promise<UpdateInfo | null>;
}

const AppCtx = createContext<Ctx | null>(null);

export function useApp(): Ctx {
  const c = useContext(AppCtx);
  if (!c) throw new Error("AppProvider missing");
  return c;
}

const AUTO_KEY = "q2a_auto_refresh";
const TICK_MS = 5000;
// A new release sits on GitHub for hours; checking every tick would just
// hammer the server's own 2-minute cache for nothing.
const UPDATE_CHECK_MS = 60 * 60 * 1000;

export function AppProvider({ children }: { children: ReactNode }) {
  const [theme, setThemeState] = useState<ThemePref>(readThemePref);
  const [toasts, setToasts] = useState<Toast[]>([]);
  const [asking, setAsking] = useState<(ConfirmOptions & { resolve: (v: boolean) => void }) | null>(null);
  const [auth, setAuth] = useState<Ctx["auth"]>("checking");
  const [authNote, setAuthNote] = useState("");
  const [autoRefresh, setAutoRefreshState] = useState(() => localStorage.getItem(AUTO_KEY) !== "0");
  const [tick, setTick] = useState(0);
  const [info, setInfo] = useState<StatusInfo | null>(null);
  const [summary, setSummary] = useState<PoolSummary | null>(null);
  const [summaryError, setSummaryError] = useState("");
  const [update, setUpdate] = useState<UpdateInfo | null>(null);
  const nextToast = useRef(1);

  useEffect(() => {
    applyTheme(theme);
    if (theme !== "auto") return;
    const mq = matchMedia("(prefers-color-scheme: dark)");
    const on = () => applyTheme("auto");
    mq.addEventListener("change", on);
    return () => mq.removeEventListener("change", on);
  }, [theme]);

  const setTheme = useCallback((t: ThemePref) => {
    localStorage.setItem(THEME_KEY, t);
    setThemeState(t);
  }, []);

  const toast = useCallback((text: string, kind: "ok" | "err" = "ok") => {
    const id = nextToast.current++;
    setToasts((l) => [...l.slice(-3), { id, text, kind }]);
    setTimeout(() => setToasts((l) => l.filter((t) => t.id !== id)), kind === "err" ? 6000 : 3500);
  }, []);

  const confirm = useCallback(
    (o: ConfirmOptions) => new Promise<boolean>((resolve) => setAsking({ ...o, resolve })),
    [],
  );

  const settle = (v: boolean) => {
    asking?.resolve(v);
    setAsking(null);
  };

  /* sign-in state */
  useEffect(() => {
    setUnauthorizedHandler(() => {
      setAuth((cur) => {
        if (cur === "in") setAuthNote(t("登录会话已过期，请重新登录。"));
        return "out";
      });
    });
    api("/admin/auth/me", { quiet: true }).then(
      () => setAuth("in"),
      () => setAuth("out"),
    );
  }, []);

  const signedIn = useCallback(() => {
    setAuthNote("");
    setAuth("in");
  }, []);

  const signOut = useCallback(async () => {
    try {
      await api("/admin/auth/logout", { method: "POST", quiet: true });
    } catch {
      /* the cookie is cleared by the server; the page shows sign-in either way */
    }
    setInfo(null);
    setSummary(null);
    setAuthNote("");
    setAuth("out");
  }, []);

  /* clock for polling */
  const setAutoRefresh = useCallback((v: boolean) => {
    localStorage.setItem(AUTO_KEY, v ? "1" : "0");
    setAutoRefreshState(v);
  }, []);
  const refresh = useCallback(() => setTick((t) => t + 1), []);

  useEffect(() => {
    if (auth !== "in" || !autoRefresh) return;
    const id = setInterval(() => {
      if (document.visibilityState === "visible") setTick((t) => t + 1);
    }, TICK_MS);
    const onVisible = () => {
      if (document.visibilityState === "visible") setTick((t) => t + 1);
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      clearInterval(id);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [auth, autoRefresh]);

  /* constants and the pool summary, shared by the shell and every page */
  const [infoRev, setInfoRev] = useState(0);
  const [summaryRev, setSummaryRev] = useState(0);
  const reloadInfo = useCallback(() => setInfoRev((n) => n + 1), []);
  const reloadSummary = useCallback(() => setSummaryRev((n) => n + 1), []);

  useEffect(() => {
    if (auth !== "in") return;
    api<StatusInfo>("/admin/info").then(setInfo, () => {});
  }, [auth, infoRev]);

  /* GitHub release check: any page can show the badge, not only Settings. */
  const checkUpdate = useCallback(async (opts: { force?: boolean; quiet?: boolean } = {}) => {
    try {
      const data = await api<UpdateInfo>(
        "/admin/update/check" + (opts.force ? "?force=1" : ""),
        opts.quiet ? { quiet: true } : undefined,
      );
      setUpdate(data);
      return data;
    } catch (e) {
      if (!opts.quiet && !(e instanceof ApiError && e.unauthorized)) {
        setUpdate({ error: t("检查失败：{error}", { error: errMessage(e) }), error_code: "check_failed" });
      }
      return null;
    }
  }, []);

  useEffect(() => {
    if (auth !== "in") return;
    void checkUpdate();
    const id = setInterval(() => {
      if (document.visibilityState === "visible") void checkUpdate();
    }, UPDATE_CHECK_MS);
    return () => clearInterval(id);
  }, [auth, checkUpdate]);

  useEffect(() => {
    if (auth !== "in") return;
    const ac = new AbortController();
    api<PoolSummary>("/admin/accounts/summary", { signal: ac.signal }).then(
      (s) => {
        setSummary(s);
        setSummaryError("");
      },
      (e) => {
        if (!isAbort(e)) setSummaryError(errMessage(e));
      },
    );
    return () => ac.abort();
  }, [auth, tick, summaryRev]);

  const value = useMemo<Ctx>(
    () => ({
      theme, setTheme, toast, confirm, auth, authNote, signedIn, signOut,
      autoRefresh, setAutoRefresh, tick, refresh, info, reloadInfo, summary, summaryError, reloadSummary,
      update, checkUpdate,
    }),
    [theme, setTheme, toast, confirm, auth, authNote, signedIn, signOut, autoRefresh, setAutoRefresh, tick, refresh, info, reloadInfo, summary, summaryError, reloadSummary, update, checkUpdate],
  );

  return (
    <AppCtx.Provider value={value}>
      {children}
      <div className="toast-root" aria-live="polite">
        {toasts.map((t) => (
          <div key={t.id} className={`toast ${t.kind === "err" ? "toast-err" : ""}`} role={t.kind === "err" ? "alert" : "status"}>
            {t.text}
          </div>
        ))}
      </div>
      <Modal open={!!asking} onClose={() => settle(false)} className="dialog dialog-sm" label={asking?.title ?? ""}>
        {asking && (
          <>
            <div className="dialog-head">
              <h2 className="t-section">{asking.title}</h2>
            </div>
            {asking.body && <div className="dialog-body">{asking.body}</div>}
            <div className="dialog-foot">
              <Button onClick={() => settle(false)}>{t("取消")}</Button>
              <Button variant={asking.danger ? "danger" : "primary"} onClick={() => settle(true)} autoFocus>
                {asking.confirmLabel ?? t("确定")}
              </Button>
            </div>
          </>
        )}
      </Modal>
    </AppCtx.Provider>
  );
}

/* ───────── polling hook ───────── */

interface PollState<T> {
  data: T | null;
  error: string;
  loading: boolean;
}

/** Fetches on mount, whenever deps change, on every refresh tick and on reload(). Keeps the last data while a refetch runs. */
export function usePoll<T>(
  fetcher: (signal: AbortSignal) => Promise<T>,
  deps: unknown[],
  opts: { enabled?: boolean; live?: boolean } = {},
) {
  const { tick } = useApp();
  const enabled = opts.enabled ?? true;
  const live = opts.live ?? true;
  const [state, setState] = useState<PollState<T>>({ data: null, error: "", loading: enabled });
  const [manual, setManual] = useState(0);
  const fnRef = useRef(fetcher);
  fnRef.current = fetcher;

  useEffect(() => {
    if (!enabled) return;
    const ac = new AbortController();
    setState((s) => ({ ...s, loading: true }));
    fnRef.current(ac.signal).then(
      (data) => setState({ data, error: "", loading: false }),
      (e) => {
        if (isAbort(e) || (e && e.unauthorized)) return;
        setState((s) => ({ ...s, error: errMessage(e), loading: false }));
      },
    );
    return () => ac.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, live ? tick : 0, manual, enabled]);

  const reload = useCallback(() => setManual((m) => m + 1), []);
  return { ...state, reload };
}
