import { useEffect, useMemo, useState, type SyntheticEvent } from "react";
import { api, errMessage, ApiError } from "../api";
import { useApp, usePoll } from "../store";
import { t, locale } from "../i18n";
import { fmtFullDateTime } from "../format";
import { Icon } from "../components/Icon";
import { Button, ErrorLine, Field, IconButton, Pill, SearchInput } from "../components/ui";
import { BILLING_MODES, NewKeyDialog, rich, type KeyList } from "../components/KeyParts";
import { AboutModal, useAboutModal } from "../components/AboutModal";
import type { UpdateInfo } from "../types";

/* ───────── wire types ───────── */

interface ConfigField {
  key: string;
  type: "bool" | "int" | "list" | "string";
  value: unknown;
  apply: "hot" | "new_sessions" | "restart";
  locked_by?: string;
  pending_restart?: boolean;
  in_file?: boolean;
  comment?: string;
}
/** One model_routes row: maps a model name a client may send onto a fixed tier; the same name is also how it is listed on /v1/models. */
interface ModelRoute { pattern: string; tier: string; effort?: string }
interface ConfigView {
  path: string;
  hash: string;
  error?: string;
  fields: ConfigField[];
  retired?: RetiredKey[];
  admin_api_keys: KeyList;
  admin_password?: { locked_by?: string };
  model_routes: ModelRoute[];
}
/** A retired key config.yaml still sets, or a retired environment variable still set (env). */
interface RetiredKey { key: string; note: string; env?: boolean }
interface ConfigResult { applied?: string[]; restart?: string[] }

const APPLY: Record<ConfigField["apply"], [string, "ok" | "info" | "muted"]> = {
  hot: [t("保存即生效"), "ok"],
  new_sessions: [t("新会话生效"), "info"],
  restart: [t("重启后生效"), "muted"],
};
/** Why a check found no release: a short label, then what it means for the operator. */
const UPDATE_ERROR: Record<string, { label: string; hint: (u: UpdateInfo) => string; raw?: boolean }> = {
  no_release: { label: t("没有发布版本"), hint: () => t("仓库还没有发布过正式版本。") },
  repo_unreachable: {
    label: t("看不到仓库"),
    hint: (u) => t("GitHub 不公开显示 {repo}：它是私有仓库，或者改了名、删除了。这里没法检查和下载更新，需要手动替换程序。", { repo: u.repo || t("发布仓库") }),
  },
  rate_limited: { label: t("请求太频繁"), hint: () => t("GitHub 暂时限制了请求次数，过几分钟再检查。") },
  check_failed: { label: t("连不上 GitHub"), hint: () => t("检查服务器的网络，或在下面的配置项里设置 proxy_url。"), raw: true },
};
/** Shown in an empty text setting: what leaving it empty means. */
const EMPTY_MEANS: Record<string, string> = {
  tls_cert_file: t("留空不启用 HTTPS"),
  tls_key_file: t("留空不启用 HTTPS"),
  proxy_url: t("留空直连，例如 http://127.0.0.1:7890"),
  alert_webhook_url: t("留空不发告警"),
};

function describeChange(r: ConfigResult): string {
  const parts: string[] = [];
  if (r.applied?.length) parts.push(t("已生效：{list}", { list: r.applied.join(t("、")) }));
  if (r.restart?.length) parts.push(t("重启后生效：{list}", { list: r.restart.join(t("、")) }));
  return parts.length ? parts.join(t("；")) : t("没有变化");
}

export function Settings() {
  const { toast, confirm, reloadInfo } = useApp();
  const cfg = usePoll((signal) => api<ConfigView>("/admin/config", { signal }), [], { live: false });
  const view = cfg.data;
  const [dirty, setDirty] = useState<Record<string, unknown>>({});
  const [filter, setFilter] = useState("");
  const [saving, setSaving] = useState(false);
  const [newKey, setNewKey] = useState("");

  useEffect(() => setDirty({}), [view?.hash]);

  const onError = async (e: unknown, failed: (error: string) => string) => {
    if (e instanceof ApiError && e.unauthorized) return;
    if (e instanceof ApiError && e.code === "config_changed") {
      toast(t("config.yaml 在此期间被改过，已重新载入，请重新修改"), "err");
      cfg.reload();
      return;
    }
    toast(failed(errMessage(e)), "err");
  };

  const fields = useMemo(() => {
    const q = filter.trim().toLowerCase();
    return (view?.fields ?? []).filter((f) => !q || f.key.toLowerCase().includes(q) || (f.comment ?? "").toLowerCase().includes(q));
  }, [view, filter]);

  const dirtyKeys = Object.keys(dirty);

  const save = async () => {
    if (!view) return;
    const bad = dirtyKeys.find((k) => typeof dirty[k] === "number" && !Number.isInteger(dirty[k]));
    if (bad) return toast(t("{key} 需要填整数", { key: bad }), "err");
    setSaving(true);
    try {
      const res = await api<ConfigResult>("/admin/config", { method: "PUT", body: { hash: view.hash, values: dirty } });
      toast(t("已保存。{changes}", { changes: describeChange(res) }));
      setDirty({});
      cfg.reload();
      reloadInfo();
    } catch (e) {
      await onError(e, (error) => t("保存失败：{error}", { error }));
    } finally {
      setSaving(false);
    }
  };

  const reloadFromFile = async () => {
    try {
      const res = await api<ConfigResult>("/admin/config/reload", { method: "POST" });
      toast(t("已从文件重新加载。{changes}", { changes: describeChange(res) }));
      cfg.reload();
      reloadInfo();
    } catch (e) {
      await onError(e, (error) => t("重新加载失败：{error}", { error }));
    }
  };

  const keyAction = async (action: "create" | "revoke", id = "") => {
    if (!view) return;
    if (action === "revoke" && !(await confirm({ title: t("吊销 Key"), body: t("吊销后使用这个 Key 的脚本会立即无法访问。"), confirmLabel: t("吊销"), danger: true }))) return;
    try {
      const res = await api<{ key?: string }>("/admin/config/keys", { body: { hash: view.hash, kind: "admin_api_keys", action, id } });
      if (res.key) setNewKey(res.key);
      else toast(t("已吊销"));
      cfg.reload();
    } catch (e) {
      await onError(e, (error) => (action === "create" ? t("生成失败：{error}", { error }) : t("吊销失败：{error}", { error })));
    }
  };

  if (!view) return cfg.error ? <ErrorLine onRetry={cfg.reload}>{cfg.error}</ErrorLine> : <div className="skeleton" style={{ height: 360 }} />;

  return (
    <>
      <UpdatePanel onApplied={() => cfg.reload()} />

      <section className="card" aria-labelledby="cfg-title">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="cfg-title">{t("配置项")}</h2>
            <p className="card-desc">{rich(t("保存时先校验再写回 {path}，只改动修改过的行，注释和空行保留。被环境变量覆盖的项在这里不能改。"), { path: <span className="mono">{view.path}</span> })}</p>
          </div>
          <Button size="sm" onClick={() => void reloadFromFile()} title={t("手工改过文件后用它让改动生效（Windows 没有 SIGHUP）")}>{t("从文件重新加载")}</Button>
        </div>
        {view.error && <div className="card-body"><ErrorLine>{t("config.yaml 现在无法通过校验，保存前请先修正文件：{error}", { error: view.error })}</ErrorLine></div>}
        {!!view.retired?.length && <RetiredNotice items={view.retired} hash={view.hash} onDone={() => { cfg.reload(); reloadInfo(); }} onError={onError} />}
        <div className="toolbar"><SearchInput value={filter} onChange={setFilter} placeholder={t("搜索配置项或说明")} label={t("搜索配置项")} /><span className="toolbar-meta">{t("{shown} / {total} 项", { shown: fields.length, total: view.fields.length })}</span></div>
        <div className="cfg-rows">
          {fields.length === 0 && <p className="empty-title" style={{ padding: 24, textAlign: "center" }}>{t("没有匹配的配置项")}</p>}
          {fields.map((f) => {
            const [label, tone] = APPLY[f.apply] ?? APPLY.hot;
            const isDirty = f.key in dirty;
            return (
              <div key={f.key} className={`cfg-row${isDirty ? " dirty" : ""}`}>
                <div className="cfg-key">
                  <div className="mono t-strong">{f.key}</div>
                  {f.comment && <p className="field-hint">{f.comment}</p>}
                </div>
                <div className="cfg-control">
                  <ConfigControl f={f} value={isDirty ? dirty[f.key] : f.value} onChange={(v) => setDirty((d) => {
                    const n = { ...d };
                    if (JSON.stringify(v) === JSON.stringify(f.value)) delete n[f.key];
                    else n[f.key] = v;
                    return n;
                  })} />
                </div>
                <div className="cfg-badges">
                  <Pill tone={tone}>{label}</Pill>
                  {f.locked_by && <Pill tone="warn" title={t("由环境变量设置，改文件不会生效")}>{f.locked_by}</Pill>}
                  {f.pending_restart && <Pill tone="warn">{t("待重启")}</Pill>}
                  {f.in_file === false && <Pill tone="muted" title={t("文件里没有这一项，显示的是默认值")}>{t("默认值")}</Pill>}
                </div>
              </div>
            );
          })}
        </div>
      </section>

      <ModelRoutesCard view={view} onDone={() => cfg.reload()} onError={onError} />

      <KeyCard title={t("管理 API Key")} desc={rich(t("脚本调用 {admin}，不能访问 {v1}。推理 Key 在「API Key」页。"), { admin: <span className="mono">/admin/*</span>, v1: <span className="mono">/v1/*</span> })} list={view.admin_api_keys}
        onCreate={() => void keyAction("create")} onRevoke={(id) => void keyAction("revoke", id)} />

      <PasswordCard view={view} onDone={() => cfg.reload()} onError={onError} />

      {dirtyKeys.length > 0 && (
        <div className="bulkbar" role="toolbar" aria-label={t("未保存的修改")}>
          <span className="bulk-count">{rich(t("{count} 项未保存"), { count: <strong>{dirtyKeys.length}</strong> })}</span>
          <Button size="sm" variant="ghost" onClick={() => setDirty({})}>{t("放弃")}</Button>
          <Button size="sm" variant="primary" loading={saving} onClick={() => void save()}>{t("保存")}</Button>
        </div>
      )}

      <NewKeyDialog value={newKey} onClose={() => setNewKey("")} />
    </>
  );
}

/* ───────── retired keys ───────── */

function RetiredNotice({ items, hash, onDone, onError }: {
  items: RetiredKey[]; hash: string; onDone: () => void; onError: (e: unknown, failed: (error: string) => string) => Promise<void>;
}) {
  const { toast, confirm } = useApp();
  const [busy, setBusy] = useState(false);
  const inFile = items.filter((r) => !r.env).length;
  const inEnv = items.length - inFile;
  const where = inFile && inEnv
    ? t("config.yaml 里还有 {file} 个，环境变量里还有 {env} 个旧版本的配置项", { file: inFile, env: inEnv })
    : inFile
      ? t("config.yaml 里还有 {n} 个旧版本的配置项", { n: inFile })
      : t("环境变量里还有 {n} 个旧版本的配置项", { n: inEnv });

  const remove = async () => {
    const ok = await confirm({
      title: t("删除旧配置项"),
      body: inFile === 1
        ? t("从 config.yaml 删掉这 1 个已停用的配置项和写在它上面的注释，其余内容原样保留。它已经不生效，删除不影响现在的运行。")
        : t("从 config.yaml 删掉这 {n} 个已停用的配置项和写在它们上面的注释，其余内容原样保留。它们已经不生效，删除不影响现在的运行。", { n: inFile }),
      confirmLabel: t("删除"),
    });
    if (!ok) return;
    setBusy(true);
    try {
      await api("/admin/config/retired", { body: { hash } });
      toast(inFile === 1 ? t("已从 config.yaml 删除 1 个旧配置项") : t("已从 config.yaml 删除 {n} 个旧配置项", { n: inFile }));
      onDone();
    } catch (e) {
      await onError(e, (error) => t("删除旧配置项失败：{error}", { error }));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="card-body">
      <div className="alert alert-info retired-alert">
        <Icon name="info" size={16} />
        <div className="alert-text">
          <span className="alert-title">{where}</span>
          <span className="alert-detail">{inEnv ? t("已经停用、不再生效；环境变量要在启动命令或 compose 文件里删掉。") : t("已经停用、不再生效。")}</span>
        </div>
        {inFile > 0 && <Button size="sm" loading={busy} onClick={() => void remove()}>{t("从 config.yaml 删除")}</Button>}
      </div>
      <details className="retired-more">
        <summary>{t("查看每一项现在的固定行为")}</summary>
        <ul className="retired-list">
          {items.map((r) => <li key={r.key}>{rich(r.env ? t("{key}（环境变量）：{note}") : t("{key}：{note}"), { key: <span className="mono">{r.key}</span>, note: r.note })}</li>)}
        </ul>
      </details>
    </div>
  );
}

/* ───────── config controls ───────── */

function ConfigControl({ f, value, onChange }: { f: ConfigField; value: unknown; onChange: (v: unknown) => void }) {
  const disabled = !!f.locked_by;
  const label = f.key;
  switch (f.type) {
    case "bool":
      return (
        <select className="select sm" name={label} aria-label={label} disabled={disabled} value={String(!!value)} onChange={(e) => onChange(e.target.value === "true")}>
          <option value="true">true</option>
          <option value="false">false</option>
        </select>
      );
    case "int":
      return <input className="input sm mono-input" name={label} aria-label={label} type="number" step={1} disabled={disabled} value={value === undefined || Number.isNaN(value) ? "" : String(value)} onChange={(e) => onChange(e.target.value.trim() === "" ? NaN : Number(e.target.value))} />;
    case "list":
      return <input className="input sm mono-input" name={label} aria-label={label} disabled={disabled} value={Array.isArray(value) ? value.join(", ") : ""} placeholder={t("用逗号分隔")} onChange={(e) => onChange(e.target.value.split(/[,\n]/).map((s) => s.trim()).filter(Boolean))} />;
    default:
      if (f.key === "billing_mode") {
        return (
          <select className="select sm" name={label} aria-label={label} disabled={disabled} value={String(value)} onChange={(e) => onChange(e.target.value)}>
            {BILLING_MODES.map(([m, text]) => <option key={m} value={m}>{t("{mode}（{label}）", { mode: m, label: text })}</option>)}
          </select>
        );
      }
      return <input className="input sm mono-input" name={label} aria-label={label} disabled={disabled} value={String(value ?? "")} placeholder={EMPTY_MEANS[f.key]} onChange={(e) => onChange(e.target.value)} />;
  }
}

/* ───────── model routes ───────── */

/** The pinned thinking_effort a route may carry; "" leaves it unpinned. */
const ROUTE_EFFORTS = ["", "off", "low", "medium", "high", "max"] as const;

function ModelRoutesCard({ view, onDone, onError }: {
  view: ConfigView; onDone: () => void; onError: (e: unknown, failed: (error: string) => string) => Promise<void>;
}) {
  const { toast } = useApp();
  const [rows, setRows] = useState<ModelRoute[]>(view.model_routes);
  const [tiers, setTiers] = useState<string[]>([]);
  const [defaults, setDefaults] = useState<ModelRoute[] | null>(null);
  const [saving, setSaving] = useState(false);

  useEffect(() => setRows(view.model_routes), [view.model_routes]);
  useEffect(() => {
    void api<{ tiers: { id: string }[]; defaults: ModelRoute[] }>("/admin/config/model-routes")
      .then((r) => { setTiers(r.tiers.map((x) => x.id)); setDefaults(r.defaults); })
      .catch(() => {});
  }, []);

  const dirty = JSON.stringify(rows) !== JSON.stringify(view.model_routes);
  const tierOptions = tiers.length ? tiers : Array.from(new Set(rows.map((r) => r.tier)));

  const update = (i: number, patch: Partial<ModelRoute>) =>
    setRows((rs) => rs.map((r, idx) => (idx === i ? { ...r, ...patch } : r)));
  const remove = (i: number) => setRows((rs) => rs.filter((_, idx) => idx !== i));
  const add = () => setRows((rs) => [...rs, { pattern: "", tier: tierOptions[0] ?? "quick-fast" }]);

  const save = async () => {
    setSaving(true);
    try {
      await api<ConfigResult>("/admin/config/model-routes", { method: "PUT", body: { hash: view.hash, routes: rows } });
      toast(t("已保存模型路由。"));
      onDone();
    } catch (e) {
      await onError(e, (error) => t("保存模型路由失败：{error}", { error }));
    } finally {
      setSaving(false);
    }
  };

  return (
    <section className="card" aria-labelledby="routes-title">
      <div className="card-head">
        <div>
          <h2 className="card-title" id="routes-title">{t("模型名称映射")}</h2>
          <p className="card-desc">
            {rich(t("把客户端发来的模型名换成下面三档里的一档；三档本身（fast / balanced / smart）固定不能改，这里只决定哪些名字指向哪一档。每个名字也会同时列进 {endpoint}。"), { endpoint: <span className="mono">/v1/models</span> })}
          </p>
        </div>
        <div className="btn-row">
          {defaults && <Button size="sm" variant="ghost" onClick={() => setRows(defaults)}>{t("恢复出厂")}</Button>}
          <Button size="sm" icon="plus" onClick={add}>{t("新增一行")}</Button>
        </div>
      </div>
      <div className="card-body">
        <div className="route-head">
          <span>{t("客户端发来的模型名")}</span>
          <span>{t("对应档位")}</span>
          <span>{t("固定强度")}</span>
          <span />
        </div>
        {rows.length === 0 && (
          <p className="field-hint">{t("没有任何规则：客户端只能用三档自己的 ID（quick-fast / quick-balanced / quick-smart）调用。")}</p>
        )}
        {rows.map((r, i) => (
          <div className="route-row" key={i}>
            <input
              className="input sm mono-input"
              value={r.pattern}
              placeholder={t("例如 claude-opus-4-5 或 gpt-5")}
              aria-label={t("客户端发来的模型名")}
              onChange={(e) => update(i, { pattern: e.target.value })}
            />
            <select className="select sm" aria-label={t("对应档位")} value={r.tier} onChange={(e) => update(i, { tier: e.target.value })}>
              {(tierOptions.includes(r.tier) ? tierOptions : [r.tier, ...tierOptions]).map((id) => <option key={id} value={id}>{id}</option>)}
            </select>
            <select className="select sm" aria-label={t("固定强度")} value={r.effort ?? ""} onChange={(e) => update(i, { effort: e.target.value || undefined })}>
              {ROUTE_EFFORTS.map((eff) => <option key={eff} value={eff}>{eff || t("不固定")}</option>)}
            </select>
            <IconButton icon="trash" label={t("删除这一行")} onClick={() => remove(i)} />
          </div>
        ))}
      </div>
      {dirty && (
        <div className="card-body routes-savebar">
          <div className="btn-row" style={{ justifyContent: "flex-end" }}>
            <Button size="sm" variant="ghost" onClick={() => setRows(view.model_routes)}>{t("放弃")}</Button>
            <Button size="sm" variant="primary" loading={saving} onClick={() => void save()}>{t("保存")}</Button>
          </div>
        </div>
      )}
    </section>
  );
}

/* ───────── admin keys ───────── */

function KeyCard({ title, desc, list, onCreate, onRevoke }: {
  title: string; desc: React.ReactNode; list: KeyList;
  onCreate: () => void; onRevoke: (id: string) => void;
}) {
  return (
    <section className="card">
      <div className="card-head">
        <div><h2 className="card-title">{title}</h2><p className="card-desc">{desc}</p></div>
        <Button size="sm" icon="plus" disabled={!!list.locked_by} onClick={onCreate}>{t("生成新 Key")}</Button>
      </div>
      <div className="card-body">
        {list.keys.length === 0 && <p className="field-hint">{t("未设置")}</p>}
        {list.keys.map((k) => (
          <div key={k.id} className="key-row">
            <div className="key-main">
              <span className="mono">{k.masked} <span className="t-muted">#{k.id}</span></span>
            </div>
            <div className="btn-row">
              <Button size="sm" variant="danger-ghost" disabled={!!list.locked_by} title={t("吊销后立即失效")} onClick={() => onRevoke(k.id)}>{t("吊销")}</Button>
            </div>
          </div>
        ))}
        {list.locked_by && <p className="field-hint">{t("由环境变量 {name} 设置，不能在这里修改。", { name: list.locked_by })}</p>}
        {list.from_file && <p className="field-hint">{t("来自数据目录里的 api_key.txt；生成新 Key 后，这个 Key 会一起写进 config.yaml。")}</p>}
      </div>
    </section>
  );
}

/* ───────── password ───────── */

function PasswordCard({ view, onDone, onError }: { view: ConfigView; onDone: () => void; onError: (e: unknown, failed: (error: string) => string) => Promise<void> }) {
  const { toast } = useApp();
  const [cur, setCur] = useState("");
  const [next, setNext] = useState("");
  const [confirmPw, setConfirmPw] = useState("");
  const locked = view.admin_password?.locked_by;

  const submit = async (e: SyntheticEvent) => {
    e.preventDefault();
    if (next.length < 12) return toast(t("新密码至少 12 个字符"), "err");
    if (next !== confirmPw) return toast(t("两次输入的新密码不一致"), "err");
    try {
      await api("/admin/config/password", { body: { hash: view.hash, current: cur, new: next } });
      setCur(""); setNext(""); setConfirmPw("");
      toast(t("密码已修改，其他控制台会话已退出"));
      onDone();
    } catch (err) {
      await onError(err, (error) => t("修改密码失败：{error}", { error }));
    }
  };

  return (
    <section className="card">
      <div className="card-head"><div><h2 className="card-title">{t("管理员密码")}</h2><p className="card-desc">{t("修改后其他已登录的控制台会话会退出。")}</p></div></div>
      <form className="card-body stack pass-form" onSubmit={submit}>
        {locked && <p className="field-hint">{t("管理员密码由环境变量 {name} 设置，不能在这里修改。", { name: locked })}</p>}
        <input id="admin-username" name="username" type="text" value="root" autoComplete="username" readOnly hidden />
        <Field label={t("当前密码")} htmlFor="pw-cur"><input id="pw-cur" type="password" autoComplete="current-password" value={cur} onChange={(e) => setCur(e.target.value)} disabled={!!locked} /></Field>
        <div className="form-row">
          <Field label={t("新密码")} htmlFor="pw-new" hint={t("至少 12 个字符")}><input id="pw-new" type="password" autoComplete="new-password" value={next} onChange={(e) => setNext(e.target.value)} disabled={!!locked} /></Field>
          <Field label={t("确认新密码")} htmlFor="pw-confirm"><input id="pw-confirm" type="password" autoComplete="new-password" value={confirmPw} onChange={(e) => setConfirmPw(e.target.value)} disabled={!!locked} /></Field>
        </div>
        <div className="row-end"><Button type="submit" variant="primary" disabled={!!locked || !cur || !next}>{t("修改密码")}</Button></div>
      </form>
    </section>
  );
}

/* ───────── version and self-update ───────── */

/** A failed check: what went wrong in a word, what it means, and the raw error when it helps. */
function UpdateError({ u }: { u: UpdateInfo }) {
  const known = UPDATE_ERROR[u.error_code ?? ""];
  return (
    <>
      <Pill tone="warn">{known?.label ?? t("检查失败")}</Pill>
      {known && <span className="t-caption"> {known.hint(u)}</span>}
      {(!known || known.raw) && <span className="t-caption mono"> {u.error}</span>}
    </>
  );
}

const UPDATE_WAIT_MS = 3 * 60 * 1000;

function UpdatePanel({ onApplied }: { onApplied: () => void }) {
  const { toast, confirm, info, update: u, checkUpdate } = useApp();
  const [checking, setChecking] = useState(false);
  const [progress, setProgress] = useState<{ text: string; tone: "info" | "warn" } | null>(null);
  const about = useAboutModal(info?.version);

  const check = async (force: boolean) => {
    setChecking(true);
    await checkUpdate({ force });
    setChecking(false);
  };

  const blocker = (() => {
    if (!u || u.error || !u.available) return "";
    if (!u.has_package) return t("这个版本没有适合 {platform} 的安装包，需要手动更新。", { platform: u.platform ?? "" });
    if (!u.can_install) return t("没法替换程序文件：{reason}。用 Docker 部署时请拉取新镜像升级。", { reason: u.install_error || t("未知原因") });
    if (u.applying) return t("正在更新。");
    return "";
  })();
  const canApply = !!u && !!u.available && !!u.has_package && !!u.can_install && !u.applying && !u.error && !progress;

  const apply = async () => {
    if (!u?.latest) return;
    const ok = u.seamless
      ? await confirm({ title: t("更新到 {version}", { version: u.latest }), body: t("无缝更新：新版本接管端口后，旧版本把正在处理的请求跑完再退出；更新期间照常接收新请求。"), confirmLabel: t("更新") })
      : await confirm({ title: t("更新到 {version}", { version: u.latest }), body: t("更新后会重启：正在处理的请求最多等 60 秒，期间新请求返回 503。"), confirmLabel: t("更新并重启") });
    if (!ok) return;
    setProgress({ text: t("正在下载并校验…"), tone: "info" });
    try {
      await api("/admin/update/apply", { body: { tag: u.latest } });
    } catch (e) {
      setProgress(null);
      toast(t("更新失败：{error}", { error: errMessage(e) }), "err");
      void check(true);
      return;
    }
    setProgress({ text: u.seamless ? t("已安装，正在交接给新版本…") : t("已安装，正在等待进行中的请求结束并重启…"), tone: "info" });
    const deadline = Date.now() + UPDATE_WAIT_MS;
    while (Date.now() < deadline) {
      await new Promise((r) => setTimeout(r, 2000));
      try {
        // /healthz needs no session, so it still answers after the restart dropped the sign-in.
        // It names the version only to a signed-in caller: an answer without one means the
        // session did not survive, which only the new process can tell us.
        const data = await (await fetch("/healthz", { cache: "no-store" })).json();
        if (data?.version === u.latest || (data?.status && data.version === undefined)) {
          setProgress({ text: t("已更新到 {version}，页面即将刷新。", { version: u.latest }), tone: "info" });
          setTimeout(() => location.reload(), 1200);
          return;
        }
      } catch {
        /* the program is between versions; keep waiting */
      }
      if (u.seamless) {
        // The old version keeps serving while the new one starts. If the new one
        // cannot, the old one is told and says why: waiting out the three
        // minutes would only hide that.
        const chk = await checkUpdate({ quiet: true });
        if (chk?.apply_failure) {
          setProgress(null);
          toast(t("更新失败：{error}", { error: chk.apply_failure }), "err");
          return;
        }
      }
    }
    setProgress({ text: t("等了 3 分钟还没看到新版本。程序可能没有自动重启：请到服务器上确认进程是否在运行，必要时手动启动。"), tone: "warn" });
    onApplied();
  };

  return (
    <>
    <section className="card" aria-labelledby="upd-title">
      <div className="card-head">
        <div><h2 className="card-title" id="upd-title">{t("版本与更新")}</h2><p className="card-desc">{u?.checked_at ? t("上次检查 {time}，结果最多缓存 2 分钟。", { time: new Date(u.checked_at * 1000).toLocaleTimeString(locale(), { hour12: false }) }) : t("从 GitHub Releases 检查是否有新版本。")}</p></div>
        <div className="btn-row">
          <Button size="sm" variant="ghost" icon="info" onClick={about.openManually}>{t("关于")}</Button>
          <Button size="sm" icon="refresh" loading={checking} disabled={!!progress} onClick={() => void check(true)}>{t("检查更新")}</Button>
          <Button size="sm" variant="primary" disabled={!canApply} onClick={() => void apply()}>{t("一键更新")}</Button>
        </div>
      </div>
      <div className="card-body">
        {!u ? <div className="skeleton" style={{ height: 52 }} /> : (
          <dl className="kv">
            <dt>{t("当前版本")}</dt>
            <dd><span className="mono t-strong">{u.current || "-"}</span> {!u.current_known && <span className="t-caption">{t("自编译或未标注版本，无法与发布版本比较")}</span>}</dd>
            {u.platform && <><dt>{t("平台")}</dt><dd className="mono">{u.platform}</dd></>}
            {u.error ? (
              <><dt>{t("检查结果")}</dt><dd><UpdateError u={u} /></dd></>
            ) : u.latest ? (
              <><dt>{t("最新版本")}</dt><dd>
                <span className="mono t-strong">{u.url && /^https:\/\//i.test(u.url) ? <a href={u.url} target="_blank" rel="noopener noreferrer">{u.latest}</a> : u.latest}</span>{" "}
                {u.available ? <Pill tone="info">{t("有新版本")}</Pill> : <Pill tone="ok">{t("已是最新")}</Pill>}
                {u.published_at && <span className="t-caption"> {fmtFullDateTime(Date.parse(u.published_at) / 1000)}</span>}
              </dd></>
            ) : null}
            {blocker && <><dt /><dd className="field-hint">{blocker}</dd></>}
            {u.apply_failure && <><dt>{t("上次更新")}</dt><dd><Pill tone="warn">{t("没有成功")}</Pill> <span className="t-caption">{t("新版本没能启动，旧版本仍在服务：{reason}。详情见服务日志。", { reason: u.apply_failure })}</span></dd></>}
            {u.available && u.notes && <><dt>{t("更新内容")}</dt><dd><details><summary className="t-caption">{t("展开")}</summary><pre className="cb-text">{u.notes}</pre></details></dd></>}
            {progress && <><dt>{t("进度")}</dt><dd><Pill tone={progress.tone === "warn" ? "warn" : "info"}>{progress.text}</Pill></dd></>}
          </dl>
        )}
      </div>
    </section>
    <AboutModal {...about} />
    </>
  );
}
