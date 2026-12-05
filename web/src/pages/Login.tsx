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
      <form className="login-card" onSubmit={submit}>
        <svg width="40" height="40" viewBox="0 0 32 32" aria-hidden="true">
          <rect width="32" height="32" rx="8" fill="var(--solid)" />
          <path d="M9 16.5 14 21.5 23.5 10.5" fill="none" stroke="var(--on-solid)" strokeWidth="3" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
        <div>
          <h1 className="login-title">quick2api 控制台</h1>
          <p className="login-sub">登录后管理账号池、查看用量与日志。</p>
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
      </form>
    </div>
  );
}
