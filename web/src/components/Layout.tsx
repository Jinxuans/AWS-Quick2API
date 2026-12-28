import { useEffect, useMemo, useState } from "react";
import { Link, NavLink, Outlet, useLocation, useSearchParams } from "react-router-dom";
import { useApp } from "../store";
import { Icon, type IconName } from "../components/Icon";
import { IconButton, Pill } from "../components/ui";
import { LangSwitch } from "../components/LangSwitch";
import { t } from "../i18n";
import { RequestDrawer } from "../pages/RequestDrawer";
import { fmtNum } from "../format";
import { RequestLinkContext } from "../requestLink";

interface NavItem {
  to: string;
  label: string;
  icon: IconName;
  end?: boolean;
  badge?: string;
  badgeTone?: "warn" | "err";
}

const TITLES: Record<string, string> = {
  "/": t("概览"),
  "/accounts": t("账号池"),
  "/keys": "API Key",
  "/requests": t("请求记录"),
  "/usage": t("用量统计"),
  "/logs": t("运行日志"),
  "/playground": t("调试"),
  "/prompts": t("提示词"),
  "/settings": t("设置"),
};

function Logo({ size = 28 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 32 32" aria-hidden="true">
      <rect width="32" height="32" rx="8" fill="var(--solid)" />
      <path d="M9 16.5 14 21.5 23.5 10.5" fill="none" stroke="var(--on-solid)" strokeWidth="3" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

export function Layout() {
  const app = useApp();
  const { summary, summaryError, info } = app;
  const loc = useLocation();
  const [params, setParams] = useSearchParams();
  const [navOpen, setNavOpen] = useState(false);

  useEffect(() => setNavOpen(false), [loc.pathname]);

  const reqId = params.get("req") ?? "";
  const reqSession = params.get("rsess") ?? "";
  const requestLink = useMemo(
    () => ({
      open: (id: string, session?: string) =>
        setParams((p) => {
          const n = new URLSearchParams(p);
          n.set("req", id);
          if (session) n.set("rsess", session);
          else n.delete("rsess");
          return n;
        }),
      enabled: !!info?.request_log,
    }),
    [setParams, info?.request_log],
  );
  const closeRequest = () =>
    setParams((p) => {
      const n = new URLSearchParams(p);
      n.delete("req");
      n.delete("rsess");
      return n;
    });

  const needAttention = summary ? summary.states.auth + summary.states.subscription_expired : 0;
  const nav: NavItem[] = [
    { to: "/", label: t("概览"), icon: "dashboard", end: true },
    {
      to: "/accounts",
      label: t("账号池"),
      icon: "users",
      badge: summary ? fmtNum(summary.total) : undefined,
      badgeTone: needAttention > 0 ? "err" : undefined,
    },
    { to: "/keys", label: "API Key", icon: "key" },
    { to: "/requests", label: t("请求记录"), icon: "list" },
    { to: "/usage", label: t("用量统计"), icon: "chart" },
    { to: "/logs", label: t("运行日志"), icon: "terminal" },
    { to: "/playground", label: t("调试"), icon: "flask" },
    { to: "/prompts", label: t("提示词"), icon: "message" },
    { to: "/settings", label: t("设置"), icon: "sliders" },
  ];

  const health = (() => {
    if (summaryError && !summary) return { tone: "err" as const, text: t("连接异常") };
    if (!summary) return { tone: "muted" as const, text: t("连接中") };
    const live = summary.total - summary.states.disabled;
    const avail = summary.states.available;
    if (summary.total === 0) return { tone: "warn" as const, text: t("未配置账号") };
    if (avail === 0) return { tone: "err" as const, text: t("无可用账号") };
    if (summary.upstream?.status === "degraded") return { tone: "warn" as const, text: t("上游异常 · 5xx {pct}%", { pct: Math.round(summary.upstream.error_rate * 100) }) };
    return { tone: "ok" as const, text: t("运行中 · {avail}/{live}", { avail: fmtNum(avail), live: fmtNum(live) }) };
  })();

  const title = TITLES[loc.pathname] ?? "";

  return (
    <RequestLinkContext.Provider value={requestLink}>
      <div className="shell">
        <aside className={`sidebar${navOpen ? " open" : ""}`} aria-label={t("主导航")}>
          <div className="brand">
            <Logo />
            <div className="brand-text">
              <span className="brand-name">quick2api</span>
              <span className="brand-sub">
                {info?.version ? `v${info.version.replace(/^v/, "")}` : t("控制台")}
                {app.update?.available && (
                  <Link to="/settings" className="update-dot" title={t("有新版本 {version} 可更新", { version: app.update.latest ?? "" })} aria-label={t("有新版本")} />
                )}
              </span>
            </div>
          </div>
          <nav className="nav">
            {nav.map((n) => (
              <NavLink key={n.to} to={n.to} end={n.end} className={({ isActive }) => `nav-link${isActive ? " active" : ""}`}>
                <Icon name={n.icon} size={18} />
                <span className="nav-label">{n.label}</span>
                {n.badge && <span className={`nav-badge${n.badgeTone ? " " + n.badgeTone : ""}`}>{n.badge}</span>}
              </NavLink>
            ))}
          </nav>
          <div className="sidebar-foot">
            <div className="sidebar-tools">
              <div className="theme-switch" role="group" aria-label={t("主题")}>
                {(
                  [
                    ["auto", "monitor", t("跟随系统")],
                    ["light", "sun", t("浅色")],
                    ["dark", "moon", t("深色")],
                  ] as const
                ).map(([v, icon, label]) => (
                  <button key={v} type="button" className={app.theme === v ? "active" : ""} aria-pressed={app.theme === v} title={label} aria-label={label} onClick={() => app.setTheme(v)}>
                    <Icon name={icon} size={15} />
                  </button>
                ))}
              </div>
              <LangSwitch />
            </div>
            <button type="button" className="nav-link signout" onClick={() => void app.signOut()}>
              <Icon name="logout" size={18} />
              <span className="nav-label">{t("退出登录")}</span>
            </button>
          </div>
        </aside>
        {navOpen && <div className="nav-scrim" onClick={() => setNavOpen(false)} aria-hidden="true" />}

        <div className="main">
          <header className="topbar">
            <IconButton icon="menu" label={t("打开导航")} className="menu-btn" onClick={() => setNavOpen(true)} />
            <h1 className="topbar-title">{title}</h1>
            <div className="topbar-spacer" />
            <Pill tone={health.tone} dot>{health.text}</Pill>
            <button
              type="button"
              className={`auto-toggle${app.autoRefresh ? " on" : ""}`}
              aria-pressed={app.autoRefresh}
              title={app.autoRefresh ? t("每 5 秒自动刷新，点击暂停") : t("自动刷新已暂停，点击开启")}
              onClick={() => app.setAutoRefresh(!app.autoRefresh)}
            >
              <span className="live-dot" />
              <span className="auto-label">{app.autoRefresh ? t("自动 5s") : t("已暂停")}</span>
            </button>
            <IconButton icon="refresh" label={t("立即刷新")} onClick={app.refresh} />
          </header>
          <main className="content" id="content">
            <Outlet />
          </main>
        </div>
      </div>
      <RequestDrawer id={reqId} session={reqSession} onClose={closeRequest} />
    </RequestLinkContext.Provider>
  );
}
