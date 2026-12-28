import { lazy, Suspense, type ReactNode } from "react";
import { HashRouter, Navigate, Route, Routes } from "react-router-dom";
import { useApp } from "./store";
import { Layout } from "./components/Layout";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { Login } from "./pages/Login";
import { Overview } from "./pages/Overview";
import { Accounts } from "./pages/Accounts";
import { Requests } from "./pages/Requests";
import { Logs } from "./pages/Logs";
import { t } from "./i18n";

// The heavier pages load on first visit; the shell and the landing pages stay in the main bundle.
const Keys = lazy(() => import("./pages/Keys").then((m) => ({ default: m.Keys })));
const Usage = lazy(() => import("./pages/Usage").then((m) => ({ default: m.Usage })));
const Playground = lazy(() => import("./pages/Playground").then((m) => ({ default: m.Playground })));
const Prompts = lazy(() => import("./pages/Prompts").then((m) => ({ default: m.Prompts })));
const Settings = lazy(() => import("./pages/Settings").then((m) => ({ default: m.Settings })));

/** One route: a render failure or a failed chunk load stays inside the page, the shell stays up. */
function Page({ title, children }: { title: string; children: ReactNode }) {
  return (
    <ErrorBoundary title={title}>
      <Suspense fallback={<div className="skeleton" style={{ height: 360 }} aria-busy="true" />}>{children}</Suspense>
    </ErrorBoundary>
  );
}

export function App() {
  const { auth } = useApp();
  if (auth === "checking") return <div className="boot" aria-busy="true" />;
  if (auth === "out") return <Login />;
  return (
    <HashRouter>
      <Routes>
        <Route element={<Layout />}>
          <Route index element={<ErrorBoundary title={t("概览")}><Overview /></ErrorBoundary>} />
          <Route path="accounts" element={<ErrorBoundary title={t("账号池")}><Accounts /></ErrorBoundary>} />
          <Route path="keys" element={<Page title="API Key"><Keys /></Page>} />
          <Route path="requests" element={<ErrorBoundary title={t("请求记录")}><Requests /></ErrorBoundary>} />
          <Route path="usage" element={<Page title={t("用量统计")}><Usage /></Page>} />
          <Route path="logs" element={<ErrorBoundary title={t("运行日志")}><Logs /></ErrorBoundary>} />
          <Route path="playground" element={<Page title={t("调试")}><Playground /></Page>} />
          <Route path="prompts" element={<Page title={t("提示词")}><Prompts /></Page>} />
          <Route path="settings" element={<Page title={t("设置")}><Settings /></Page>} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </HashRouter>
  );
}
