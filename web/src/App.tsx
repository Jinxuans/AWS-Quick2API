import { HashRouter, Navigate, Route, Routes } from "react-router-dom";
import { useApp } from "./store";
import { Layout } from "./components/Layout";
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
          <Route index element={<Overview />} />
          <Route path="accounts" element={<Accounts />} />
          <Route path="requests" element={<Requests />} />
          <Route path="usage" element={<Usage />} />
          <Route path="logs" element={<Logs />} />
          <Route path="playground" element={<Playground />} />
          <Route path="settings" element={<Settings />} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </HashRouter>
  );
}
