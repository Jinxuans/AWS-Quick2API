import { useState, type SyntheticEvent } from "react";
import { api, errMessage, ApiError } from "../api";

const LOGIN_ERRORS: Record<string, string> = {
  invalid_credentials: "用户名或密码错误。",
  too_many_attempts: "失败次数过多，请 5 分钟后再试。",
};
import { useApp } from "../store";
import { Button, Field } from "../components/ui";
import { Icon } from "../components/Icon";

export function Login() {
  const app = useApp();
  const [password, setPassword] = useState("");
  const [show, setShow] = useState(false);
  const [remember, setRemember] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const submit = async (e: SyntheticEvent) => {
    e.preventDefault();
    if (!password) return;
    setBusy(true);
    setError("");
    try {
      await api("/admin/auth/login", { body: { username: "root", password, remember }, quiet: true });
      app.signedIn();
    } catch (err) {
      setError((err instanceof ApiError && LOGIN_ERRORS[err.code]) || errMessage(err));
      setPassword("");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="login">
      <div className="login-theme theme-switch" role="group" aria-label="主题">
        {(
          [
            ["auto", "monitor", "跟随系统"],
            ["light", "sun", "浅色"],
            ["dark", "moon", "深色"],
          ] as const
        ).map(([v, icon, label]) => (
          <button key={v} type="button" className={app.theme === v ? "active" : ""} aria-pressed={app.theme === v} title={label} aria-label={label} onClick={() => app.setTheme(v)}>
            <Icon name={icon} size={15} />
          </button>
        ))}
      </div>
      <form className="login-card" onSubmit={submit}>
        <div className="login-head">
          <div className="login-brand">
            <svg width="36" height="36" viewBox="0 0 32 32" aria-hidden="true">
              <rect width="32" height="32" rx="8" fill="var(--solid)" />
              <path d="M9 16.5 14 21.5 23.5 10.5" fill="none" stroke="var(--on-solid)" strokeWidth="3" strokeLinecap="round" strokeLinejoin="round" />
            </svg>
          </div>
          <div>
            <h1 className="login-title">quick2api 控制台</h1>
            <p className="login-sub">把多个 Amazon Quick 账号汇成一个 API 网关：管理账号池与 API 密钥，查看用量和日志。</p>
          </div>
        </div>
        {(error || app.authNote) && (
          <div className="error-line" role="alert">
            <Icon name="alert" size={15} />
            <span>{error || app.authNote}</span>
          </div>
        )}
        <Field label="用户名" htmlFor="login-user">
          <input id="login-user" name="username" value="root" readOnly autoComplete="username" />
        </Field>
        <Field label="密码" htmlFor="login-pass">
          <div className="pass-wrap">
            <input id="login-pass" name="password" type={show ? "text" : "password"} value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" autoFocus required />
            <button type="button" className="icon-btn" aria-label={show ? "隐藏密码" : "显示密码"} aria-pressed={show} onClick={() => setShow((s) => !s)}>
              <Icon name={show ? "eyeOff" : "eye"} size={15} />
            </button>
          </div>
        </Field>
        <label className="check">
          <input type="checkbox" name="remember" checked={remember} onChange={(e) => setRemember(e.target.checked)} />
          保持登录 14 天（默认 24 小时后过期）
        </label>
        <Button type="submit" variant="primary" loading={busy} disabled={!password}>登录</Button>
        <p className="login-hint">
          <Icon name="info" size={14} />
          <span>首次使用？管理密码未设置时，启动日志里会打印自动生成的密码，用 <code>docker compose logs</code> 查看。</span>
        </p>
      </form>
      <p className="login-foot">quick2api · Amazon Quick 账号池网关</p>
    </div>
  );
}
