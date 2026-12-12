import { HashRouter, Navigate, Route, Routes } from "react-router-dom";
import { useApp } from "./store";
import { Layout } from "./components/Layout";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { Login } from "./pages/Login";
import { Overview } from "./pages/Overview";
import { Accounts } from "./pages/Accounts";
import { Requests } from "./pages/Requests";
import { Usage } from "./pages/Usage";
import { Logs } from "./pages/Logs";
import { Playground } from "./pages/Playground";
import { Settings } from "./pages/Settings";

export function App() {
  const { auth } = useApp();
  if (auth === "checking") return <div className="boot" aria-busy="true" />;
  if (auth === "out") return <Login />;
  return (
    <HashRouter>
      <Routes>
        <Route element={<Layout />}>
          <Route index element={<ErrorBoundary title="概览"><Overview /></ErrorBoundary>} />
          <Route path="accounts" element={<ErrorBoundary title="账号池"><Accounts /></ErrorBoundary>} />
          <Route path="requests" element={<ErrorBoundary title="请求记录"><Requests /></ErrorBoundary>} />
          <Route path="usage" element={<ErrorBoundary title="用量统计"><Usage /></ErrorBoundary>} />
          <Route path="logs" element={<ErrorBoundary title="运行日志"><Logs /></ErrorBoundary>} />
          <Route path="playground" element={<ErrorBoundary title="调试"><Playground /></ErrorBoundary>} />
          <Route path="settings" element={<ErrorBoundary title="设置"><Settings /></ErrorBoundary>} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </HashRouter>
  );
}
