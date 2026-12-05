import { useEffect, useRef, useState } from "react";
import { api, errMessage } from "../api";
import { useApp } from "../store";
import { Modal } from "../components/Modal";
import { Icon } from "../components/Icon";
import { Button, Field, IconButton, Pill, Segmented, copyText } from "../components/ui";

interface LoginView {
  login_id: string;
  phase: "login" | "authorize" | "saving" | "done" | "failed";
  url: string;
  authorize_url?: string;
  expires_in_sec?: number;
  error?: string;
  account?: { id: string; email?: string };
  added?: boolean;
  usage_ok?: boolean;
  usage_note?: string;
}

const PHASE: Record<LoginView["phase"], [string, "ok" | "warn" | "err" | "info"]> = {
  login: ["等待在 quick.aws.com 登录", "warn"],
  authorize: ["等待在 AWS 授权页点「允许」", "warn"],
  saving: ["正在保存账号", "info"],
  done: ["已完成", "ok"],
  failed: ["未完成", "err"],
};
const HINT: Partial<Record<LoginView["phase"], string>> = {
  login: "在打开的页面登录要添加的账号，再在 AWS 授权页点「允许」。浏览器在这台机器上时会自动完成，不需要复制任何链接。",
  authorize: "已登录，请在 AWS 授权页点「允许」。浏览器不在这台机器上时，打开上面的授权链接。",
  saving: "正在换取 Token 并保存账号…",
};

export function AddAccountDialog({ open, onClose, onDone }: { open: boolean; onClose: () => void; onDone: () => void }) {
  const [mode, setMode] = useState<"oauth" | "import">("oauth");
  return (
    <Modal open={open} onClose={onClose} className="dialog" label="添加账号">
      <div className="dialog-head">
        <h2 className="t-section">添加账号</h2>
        <IconButton icon="x" label="关闭" onClick={onClose} />
      </div>
      <div className="dialog-body">
        <Segmented
          label="添加方式"
          value={mode}
          onChange={setMode}
          options={[
            { value: "oauth", label: "OAuth 登录" },
            { value: "import", label: "导入 JSON" },
          ]}
        />
        {mode === "oauth" ? <OAuthPane onDone={onDone} onClose={onClose} /> : <ImportPane onDone={onDone} onClose={onClose} />}
      </div>
    </Modal>
  );
}

function OAuthPane({ onDone, onClose }: { onDone: () => void; onClose: () => void }) {
  const { toast } = useApp();
  const [id, setId] = useState("");
  const [proxy, setProxy] = useState("");
  const [view, setView] = useState<LoginView | null>(null);
  const [busy, setBusy] = useState(false);
  const [paste, setPaste] = useState("");
  const [msg, setMsg] = useState<{ kind: "error" | "warn" | "ok"; text: string } | null>(null);
  const timer = useRef<number | undefined>(undefined);
  const finished = useRef("");

  const stop = () => {
    window.clearInterval(timer.current);
    timer.current = undefined;
  };
  useEffect(() => stop, []);

  const apply = (v: LoginView) => {
    setView(v);
    if ((v.phase !== "done" && v.phase !== "failed") || finished.current === v.login_id + v.phase) return;
    finished.current = v.login_id + v.phase;
    stop();
    setBusy(false);
    if (v.phase === "failed") {
      setMsg({ kind: "error", text: v.error || "登录未完成" });
      return;
    }
    const who = v.account?.email || v.account?.id || "新账号";
    const verb = v.added ? "已添加" : "已更新";
    onDone();
    if (v.usage_ok) {
      setMsg({ kind: "ok", text: `${who} ${verb}，已拉取初始配额。` });
      toast(`${who} ${verb}`);
      setTimeout(onClose, 1200);
    } else {
      setMsg({ kind: "warn", text: `${who} ${verb}，但初始配额探测失败（${v.usage_note || "请检查出口代理是否可达"}）。` });
    }
  };

  const poll = async (loginId: string) => {
    try {
      apply(await api<LoginView>("/admin/oauth/login?login_id=" + encodeURIComponent(loginId)));
    } catch (e) {
      stop();
      setBusy(false);
      setMsg({ kind: "error", text: errMessage(e) });
    }
  };

  const start = async () => {
    stop();
    setMsg(null);
    setBusy(true);
    // Opened inside the click so the popup blocker lets it through.
    const win = window.open("", "_blank");
    try {
      const v = await api<LoginView>("/admin/oauth/login", { body: { id: id.trim(), proxy_url: proxy.trim() } });
      if (win) {
        win.opener = null;
        win.location.href = v.url;
      }
      apply(v);
      timer.current = window.setInterval(() => void poll(v.login_id), 1500);
    } catch (e) {
      win?.close();
      setBusy(false);
      setMsg({ kind: "error", text: errMessage(e) });
    }
  };

  const submitPaste = async () => {
    if (!view || !paste.trim()) return;
    try {
      const v = await api<LoginView>("/admin/oauth/paste", { body: { login_id: view.login_id, url: paste.trim() } });
      setPaste("");
      setMsg(null);
      apply(v);
    } catch (e) {
      setMsg({ kind: "error", text: errMessage(e) });
      void poll(view.login_id);
    }
  };

  const cancel = async () => {
    stop();
    if (view) await api("/admin/oauth/cancel", { body: { login_id: view.login_id } }).catch(() => {});
    setView(null);
    setBusy(false);
    setMsg(null);
  };

  const ended = view && (view.phase === "done" || view.phase === "failed");
  const link = view ? (view.phase === "authorize" && view.authorize_url ? view.authorize_url : view.url) : "";

  return (
    <>
      <p>在 quick.aws.com 登录要添加的账号，登录成功后账号会自动入库并拉取初始配额。</p>
      <div className="form-row">
        <Field label="账号 ID（可选）" htmlFor="oauth-id"><input id="oauth-id" value={id} onChange={(e) => setId(e.target.value)} placeholder="留空自动生成" /></Field>
        <Field label="出口代理（可选）" htmlFor="oauth-proxy"><input id="oauth-proxy" value={proxy} onChange={(e) => setProxy(e.target.value)} placeholder="http://user:pass@host:port" /></Field>
      </div>
      {view && (
        <div className="login-progress">
          <div className="row-between">
            <Pill tone={PHASE[view.phase][1]}>{PHASE[view.phase][0]}</Pill>
            {view.expires_in_sec ? <span className="t-caption">{Math.ceil(view.expires_in_sec / 60)} 分钟内有效</span> : null}
          </div>
          <div className="copy-row">
            <input className="mono-input" readOnly value={link} aria-label="登录链接" onFocus={(e) => e.target.select()} />
            <IconButton icon="copy" label="复制链接" onClick={async () => toast((await copyText(link)) ? "已复制链接" : "剪贴板不可用，请手动复制", "ok")} />
            <a className="icon-btn" href={link} target="_blank" rel="noopener noreferrer" aria-label="在新标签页打开" title="在新标签页打开"><Icon name="external" size={16} /></a>
          </div>
          {HINT[view.phase] && <p className="field-hint">{HINT[view.phase]}</p>}
          {!ended && (
            <Field label="浏览器不在这台机器上？" hint="授权后浏览器会跳到一个本机地址，把它复制到这里。">
              <div className="copy-row">
                <input className="mono-input" value={paste} onChange={(e) => setPaste(e.target.value)} placeholder="http://127.0.0.1:…/callback?code=…" aria-label="跳转后的地址" />
                <Button onClick={() => void submitPaste()} disabled={!paste.trim()}>提交</Button>
              </div>
            </Field>
          )}
        </div>
      )}
      {msg && <div className={msg.kind === "error" ? "error-line" : `alert alert-${msg.kind === "warn" ? "warning" : "info"}`} role="alert">{msg.text}</div>}
      <div className="row-end">
        {view && !ended && <Button variant="ghost" onClick={() => void cancel()}>取消登录</Button>}
        <Button variant="primary" loading={busy} onClick={() => void start()}>{view ? (ended ? "再登录一个账号" : "登录中…") : "登录新账号"}</Button>
      </div>
    </>
  );
}

function ImportPane({ onDone, onClose }: { onDone: () => void; onClose: () => void }) {
  const { toast } = useApp();
  const [text, setText] = useState("");
  const [files, setFiles] = useState<{ name: string; payload: unknown }[]>([]);
  const [proxy, setProxy] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const pickFiles = async (list: FileList | null) => {
    if (!list) return;
    const out: { name: string; payload: unknown }[] = [];
    for (const f of Array.from(list)) {
      try {
        out.push({ name: f.name, payload: JSON.parse(await f.text()) });
      } catch {
        setError(`${f.name} 不是有效的 JSON`);
        return;
      }
    }
    setError("");
    setFiles(out);
  };

  const submit = async () => {
    setError("");
    let payload: unknown;
    if (text.trim()) {
      try {
        payload = JSON.parse(text);
      } catch {
        setError("粘贴的内容不是有效的 JSON");
        return;
      }
    }
    if (payload === undefined && files.length === 0) {
      setError("粘贴账号 JSON，或选择要导入的文件");
      return;
    }
    setBusy(true);
    try {
      const res = await api<{ added?: string[]; updated?: string[] }>("/admin/accounts/import", { body: { payload, files, proxy_url: proxy.trim() } });
      toast(`导入完成：新增 ${res.added?.length ?? 0}，更新 ${res.updated?.length ?? 0}`);
      onDone();
      onClose();
    } catch (e) {
      setError(errMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <p>粘贴账号 JSON（单个账号、数组或 <code>{"{\"accounts\":[…]}"}</code>），或选择文件。已存在的账号会被更新。</p>
      <Field label="账号 JSON" htmlFor="imp-json">
        <textarea id="imp-json" className="textarea mono-input" rows={7} value={text} onChange={(e) => setText(e.target.value)} placeholder='{"accounts":[{"id":"…","tenant_url":"…","refresh_token":"…"}]}' spellCheck={false} />
      </Field>
      <Field label="或选择文件" htmlFor="imp-files" hint={files.length ? `已选择 ${files.length} 个文件：${files.map((f) => f.name).join("、")}` : undefined}>
        <input id="imp-files" type="file" accept=".json,application/json" multiple onChange={(e) => void pickFiles(e.target.files)} />
      </Field>
      <Field label="统一出口代理（可选）" htmlFor="imp-proxy" hint="填写后覆盖导入账号自带的代理。">
        <input id="imp-proxy" value={proxy} onChange={(e) => setProxy(e.target.value)} placeholder="http://user:pass@host:port" />
      </Field>
      {error && <div className="error-line" role="alert">{error}</div>}
      <div className="row-end">
        <Button variant="primary" loading={busy} onClick={() => void submit()}>导入</Button>
      </div>
    </>
  );
}
