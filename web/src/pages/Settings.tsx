import { useEffect, useMemo, useState, type SyntheticEvent } from "react";
import { api, errMessage, ApiError } from "../api";
import { useApp, usePoll } from "../store";
import { fmtCompact, fmtFullDateTime, fmtNum } from "../format";
import { Modal } from "../components/Modal";
import { Icon } from "../components/Icon";
import { Button, ErrorLine, Field, IconButton, Pill, SearchInput, copyText } from "../components/ui";
import { OnboardingSection } from "../components/Onboarding";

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
interface KeyUsageTotals {
  requests?: number;
  total_tokens?: number;
}
interface KeyLimits {
  policy?: { name?: string; models?: string[]; expires_at?: number; daily_requests?: number; total_tokens?: number; max_concurrent?: number; rpm?: number; allowed_ips?: string[]; billing_mode?: string } | null;
  usage?: { day_requests?: number; requests?: number; tokens?: number };
  today?: KeyUsageTotals;
  month?: KeyUsageTotals;
  blocked?: string;
}
interface KeyList {
  keys: { id: string; masked: string; limits?: KeyLimits }[];
  locked_by?: string;
  from_file?: boolean;
}
interface ConfigView {
  path: string;
  hash: string;
  error?: string;
  fields: ConfigField[];
  retired?: RetiredKey[];
  api_keys: KeyList;
  admin_api_keys: KeyList;
  admin_password?: { locked_by?: string };
}
/** A retired key config.yaml still sets, or a retired environment variable still set (env). */
interface RetiredKey { key: string; note: string; env?: boolean }
interface ConfigResult { applied?: string[]; restart?: string[] }
interface UpdateInfo {
  current?: string; current_known?: boolean; platform?: string; repo?: string; latest?: string; available?: boolean;
  has_package?: boolean; can_install?: boolean; install_error?: string; applying?: boolean; seamless?: boolean; error?: string; error_code?: string;
  notes?: string; url?: string; published_at?: string; checked_at?: number;
}

const APPLY: Record<ConfigField["apply"], [string, "ok" | "info" | "muted"]> = {
  hot: ["保存即生效", "ok"],
  new_sessions: ["新会话生效", "info"],
  restart: ["重启后生效", "muted"],
};
const BLOCKED: Record<string, string> = { expired: "已过期", daily_requests: "今日请求已用完", total_tokens: "Token 已用完" };
/** Why a check found no release: a short label, then what it means for the operator. */
const UPDATE_ERROR: Record<string, { label: string; hint: (u: UpdateInfo) => string; raw?: boolean }> = {
  no_release: { label: "没有发布版本", hint: () => "仓库还没有发布过正式版本。" },
  repo_unreachable: {
    label: "看不到仓库",
    hint: (u) => `GitHub 不公开显示 ${u.repo || "发布仓库"}：它是私有仓库，或者改了名、删除了。这里没法检查和下载更新，需要手动替换程序。`,
  },
  rate_limited: { label: "请求太频繁", hint: () => "GitHub 暂时限制了请求次数，过几分钟再检查。" },
  check_failed: { label: "连不上 GitHub", hint: () => "检查服务器的网络，或在下面的配置项里设置 proxy_url。", raw: true },
};
/** The billing modes of billing_mode and of a key's limits. */
const BILLING_MODES: [string, string][] = [
  ["upstream", "上游用量"],
  ["local", "本地计数"],
];

/** Shown in an empty text setting: what leaving it empty means. */
const EMPTY_MEANS: Record<string, string> = {
  tls_cert_file: "留空不启用 HTTPS",
  tls_key_file: "留空不启用 HTTPS",
  proxy_url: "留空直连，例如 http://127.0.0.1:7890",
  alert_webhook_url: "留空不发告警",
};

function describeChange(r: ConfigResult): string {
  const parts: string[] = [];
  if (r.applied?.length) parts.push("已生效：" + r.applied.join("、"));
  if (r.restart?.length) parts.push("重启后生效：" + r.restart.join("、"));
  return parts.length ? parts.join("；") : "没有变化";
}

export function Settings() {
  const { toast, confirm, reloadInfo } = useApp();
  const cfg = usePoll((signal) => api<ConfigView>("/admin/config", { signal }), [], { live: false });
  const view = cfg.data;
  const [dirty, setDirty] = useState<Record<string, unknown>>({});
  const [filter, setFilter] = useState("");
  const [saving, setSaving] = useState(false);
  const [newKey, setNewKey] = useState("");
  const [limitFor, setLimitFor] = useState("");

  useEffect(() => setDirty({}), [view?.hash]);

  const onError = async (e: unknown, what: string) => {
    if (e instanceof ApiError && e.unauthorized) return;
    if (e instanceof ApiError && e.code === "config_changed") {
      toast("config.yaml 在此期间被改过，已重新载入，请重新修改", "err");
      cfg.reload();
      return;
    }
    toast(`${what}失败：${errMessage(e)}`, "err");
  };

  const fields = useMemo(() => {
    const q = filter.trim().toLowerCase();
    return (view?.fields ?? []).filter((f) => !q || f.key.toLowerCase().includes(q) || (f.comment ?? "").toLowerCase().includes(q));
  }, [view, filter]);

  const dirtyKeys = Object.keys(dirty);

  const save = async () => {
    if (!view) return;
    const bad = dirtyKeys.find((k) => typeof dirty[k] === "number" && !Number.isInteger(dirty[k]));
    if (bad) return toast(`${bad} 需要填整数`, "err");
    if ("request_log_content" in dirty && dirty.request_log_content !== "off") {
      const ok = await confirm({
        title: "开启对话正文记录",
        body: `开启（${String(dirty.request_log_content)}）后，提示词、回复、工具参数和结果会原样写入日志目录，不截断、不脱敏。只有已登录的管理员能在控制台读取。`,
        confirmLabel: "确定开启",
        danger: true,
      });
      if (!ok) return;
    }
    setSaving(true);
    try {
      const res = await api<ConfigResult>("/admin/config", { method: "PUT", body: { hash: view.hash, values: dirty } });
      toast("已保存。" + describeChange(res));
      setDirty({});
      cfg.reload();
      reloadInfo();
    } catch (e) {
      await onError(e, "保存");
    } finally {
      setSaving(false);
    }
  };

  const reloadFromFile = async () => {
    try {
      const res = await api<ConfigResult>("/admin/config/reload", { method: "POST" });
      toast("已从文件重新加载。" + describeChange(res));
      cfg.reload();
      reloadInfo();
    } catch (e) {
      await onError(e, "重新加载");
    }
  };

  const keyAction = async (kind: "api_keys" | "admin_api_keys", action: "create" | "revoke", id = "") => {
    if (!view) return;
    if (action === "revoke" && !(await confirm({ title: "吊销 Key", body: "吊销后使用这个 Key 的客户端会立即无法访问。", confirmLabel: "吊销", danger: true }))) return;
    try {
      const res = await api<{ key?: string }>("/admin/config/keys", { body: { hash: view.hash, kind, action, id } });
      if (res.key) setNewKey(res.key);
      else toast("已吊销");
      cfg.reload();
    } catch (e) {
      await onError(e, action === "create" ? "生成" : "吊销");
    }
  };

  if (!view) return cfg.error ? <ErrorLine onRetry={cfg.reload}>{cfg.error}</ErrorLine> : <div className="skeleton" style={{ height: 360 }} />;

  return (
    <>
      <UpdatePanel onApplied={() => cfg.reload()} />

      <section className="card" aria-labelledby="cfg-title">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="cfg-title">配置项</h2>
            <p className="card-desc">保存时先校验再写回 <span className="mono">{view.path}</span>，只改动修改过的行，注释和空行保留。被环境变量覆盖的项在这里不能改。</p>
          </div>
          <Button size="sm" onClick={() => void reloadFromFile()} title="手工改过文件后用它让改动生效（Windows 没有 SIGHUP）">从文件重新加载</Button>
        </div>
        {view.error && <div className="card-body"><ErrorLine>config.yaml 现在无法通过校验，保存前请先修正文件：{view.error}</ErrorLine></div>}
        {!!view.retired?.length && <RetiredNotice items={view.retired} hash={view.hash} onDone={() => { cfg.reload(); reloadInfo(); }} onError={onError} />}
        <div className="toolbar"><SearchInput value={filter} onChange={setFilter} placeholder="搜索配置项或说明" label="搜索配置项" /><span className="toolbar-meta">{fields.length} / {view.fields.length} 项</span></div>
        <div className="cfg-rows">
          {fields.length === 0 && <p className="empty-title" style={{ padding: 24, textAlign: "center" }}>没有匹配的配置项</p>}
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
                  {f.locked_by && <Pill tone="warn" title="由环境变量设置，改文件不会生效">{f.locked_by}</Pill>}
                  {f.pending_restart && <Pill tone="warn">待重启</Pill>}
                  {f.in_file === false && <Pill tone="muted" title="文件里没有这一项，显示的是默认值">默认值</Pill>}
                </div>
              </div>
            );
          })}
        </div>
      </section>

      <KeyCard title="推理 API Key" desc={<>访问 <span className="mono">/v1/*</span>，保存即生效。</>} list={view.api_keys} kind="api_keys" inference
        onCreate={() => void keyAction("api_keys", "create")} onRevoke={(id) => void keyAction("api_keys", "revoke", id)} onLimit={setLimitFor} />
      <KeyCard title="管理 API Key" desc={<>脚本调用 <span className="mono">/admin/*</span>，不能访问 <span className="mono">/v1/*</span>。</>} list={view.admin_api_keys} kind="admin_api_keys"
        onCreate={() => void keyAction("admin_api_keys", "create")} onRevoke={(id) => void keyAction("admin_api_keys", "revoke", id)} onLimit={() => {}} />

      <OnboardingSection keys={view.api_keys.keys} />

      <PasswordCard view={view} onDone={() => cfg.reload()} onError={onError} />

      {dirtyKeys.length > 0 && (
        <div className="bulkbar" role="toolbar" aria-label="未保存的修改">
          <span className="bulk-count"><strong>{dirtyKeys.length}</strong> 项未保存</span>
          <Button size="sm" variant="ghost" onClick={() => setDirty({})}>放弃</Button>
          <Button size="sm" variant="primary" loading={saving} onClick={() => void save()}>保存</Button>
        </div>
      )}

      <Modal open={!!newKey} onClose={() => setNewKey("")} className="dialog dialog-sm" label="新 Key 已生成">
        <div className="dialog-head"><h2 className="t-section">新 Key 已生成</h2></div>
        <div className="dialog-body">
          <p>这是完整 Key <strong>唯一一次</strong>显示，关闭后只能看到打码形式。请现在复制保存。</p>
          <div className="copy-row">
            <input id="new-key" name="new_key" className="mono-input" readOnly value={newKey} aria-label="新 Key" onFocus={(e) => e.target.select()} autoFocus />
            <Button onClick={async () => toast((await copyText(newKey)) ? "已复制" : "剪贴板不可用，请手动复制")}>复制</Button>
          </div>
        </div>
        <div className="dialog-foot"><Button variant="primary" onClick={() => setNewKey("")}>我已保存</Button></div>
      </Modal>

      <KeyLimitDialog
        keyId={limitFor}
        item={view.api_keys.keys.find((k) => k.id === limitFor)}
        onClose={() => setLimitFor("")}
        onChanged={() => cfg.reload()}
      />
    </>
  );
}

/* ───────── retired keys ───────── */

function RetiredNotice({ items, hash, onDone, onError }: {
  items: RetiredKey[]; hash: string; onDone: () => void; onError: (e: unknown, what: string) => Promise<void>;
}) {
  const { toast, confirm } = useApp();
  const [busy, setBusy] = useState(false);
  const inFile = items.filter((r) => !r.env).length;
  const inEnv = items.length - inFile;
  const where = [inFile && `config.yaml 里还有 ${inFile} 个`, inEnv && `环境变量里还有 ${inEnv} 个`].filter(Boolean).join("，");

  const remove = async () => {
    const ok = await confirm({
      title: "删除旧配置项",
      body: `从 config.yaml 删掉这 ${inFile} 个已停用的配置项和写在它们上面的注释，其余内容原样保留。它们已经不生效，删除不影响现在的运行。`,
      confirmLabel: "删除",
    });
    if (!ok) return;
    setBusy(true);
    try {
      await api("/admin/config/retired", { body: { hash } });
      toast(`已从 config.yaml 删除 ${inFile} 个旧配置项`);
      onDone();
    } catch (e) {
      await onError(e, "删除旧配置项");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="card-body">
      <div className="alert alert-info retired-alert">
        <Icon name="info" size={16} />
        <div className="alert-text">
          <span className="alert-title">{where}旧版本的配置项</span>
          <span className="alert-detail">已经停用、不再生效{inEnv ? "；环境变量要在启动命令或 compose 文件里删掉" : ""}。</span>
        </div>
        {inFile > 0 && <Button size="sm" loading={busy} onClick={() => void remove()}>从 config.yaml 删除</Button>}
      </div>
      <details className="retired-more">
        <summary>查看每一项现在的固定行为</summary>
        <ul className="retired-list">
          {items.map((r) => <li key={r.key}><span className="mono">{r.key}</span>{r.env ? "（环境变量）" : ""}：{r.note}</li>)}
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
      return <input className="input sm mono-input" name={label} aria-label={label} disabled={disabled} value={Array.isArray(value) ? value.join(", ") : ""} placeholder="用逗号分隔" onChange={(e) => onChange(e.target.value.split(/[,\n]/).map((s) => s.trim()).filter(Boolean))} />;
    default:
      if (f.key === "request_log_content") {
        return (
          <select className="select sm" name={label} aria-label={label} disabled={disabled} value={String(value)} onChange={(e) => onChange(e.target.value)}>
            {["off", "errors", "all"].map((m) => <option key={m} value={m}>{m}</option>)}
          </select>
        );
      }
      if (f.key === "billing_mode") {
        return (
          <select className="select sm" name={label} aria-label={label} disabled={disabled} value={String(value)} onChange={(e) => onChange(e.target.value)}>
            {BILLING_MODES.map(([m, text]) => <option key={m} value={m}>{m}（{text}）</option>)}
          </select>
        );
      }
      return <input className="input sm mono-input" name={label} aria-label={label} disabled={disabled} value={String(value ?? "")} placeholder={EMPTY_MEANS[f.key]} onChange={(e) => onChange(e.target.value)} />;
  }
}

/* ───────── keys ───────── */

/** A key's limits on one line (with what each has used) and its usage on the next. */
function keyUsage(l?: KeyLimits) {
  if (!l) return null;
  const p = l.policy;
  const u = l.usage ?? {};
  const rules: string[] = [];
  if (p?.name) rules.push(p.name);
  if (p?.models?.length) rules.push("模型 " + p.models.join(", "));
  if (p?.expires_at) rules.push("到期 " + fmtFullDateTime(p.expires_at));
  if (p?.daily_requests) rules.push(`每日 ${fmtNum(u.day_requests)} / ${fmtNum(p.daily_requests)} 次`);
  if (p?.total_tokens) rules.push(`Token ${fmtCompact(u.tokens)} / ${fmtCompact(p.total_tokens)}`);
  if (p?.max_concurrent) rules.push(`并发 ${p.max_concurrent}`);
  if (p?.rpm) rules.push(`每分钟 ${p.rpm} 次`);
  if (p?.allowed_ips?.length) rules.push(`限 ${p.allowed_ips.length} 个 IP / 网段`);
  if (p?.billing_mode) rules.push("计费：" + (BILLING_MODES.find(([m]) => m === p.billing_mode)?.[1] ?? p.billing_mode));
  const used = [
    `今日 ${fmtNum(l.today?.requests ?? 0)} 次，${fmtCompact(l.today?.total_tokens ?? 0)} Token`,
    `本月 ${fmtNum(l.month?.requests ?? 0)} 次，${fmtCompact(l.month?.total_tokens ?? 0)} Token`,
  ];
  if (!p?.total_tokens) used.push(`累计 ${fmtCompact(u.tokens)} Token`);
  const blocked = l.blocked ? BLOCKED[l.blocked] : "";
  return (
    <>
      <span className={`key-limits${blocked ? " is-blocked" : ""}`}>{blocked ? blocked + " · " : ""}{rules.length ? rules.join(" · ") : "不限"}</span>
      <span className="key-limits">{used.join(" · ")}</span>
    </>
  );
}

function KeyCard({ title, desc, list, kind, inference, onCreate, onRevoke, onLimit }: {
  title: string; desc: React.ReactNode; list: KeyList; kind: string; inference?: boolean;
  onCreate: () => void; onRevoke: (id: string) => void; onLimit: (id: string) => void;
}) {
  const last = kind === "api_keys" && list.keys.length <= 1;
  return (
    <section className="card">
      <div className="card-head">
        <div><h2 className="card-title">{title}</h2><p className="card-desc">{desc}</p></div>
        <Button size="sm" icon="plus" disabled={!!list.locked_by} onClick={onCreate}>生成新 Key</Button>
      </div>
      <div className="card-body">
        {list.keys.length === 0 && <p className="field-hint">未设置</p>}
        {list.keys.map((k) => (
          <div key={k.id} className="key-row">
            <div className="key-main">
              <span className="mono">{k.masked} <span className="t-muted">#{k.id}</span></span>
              {inference && keyUsage(k.limits)}
            </div>
            <div className="btn-row">
              {inference && <Button size="sm" variant="ghost" onClick={() => onLimit(k.id)} title="可用模型、过期时间、每日请求数、总 Token 数、并发与每分钟请求数">限制</Button>}
              {inference && <a className="btn btn-ghost btn-sm" href={`/admin/keys/${k.id}/usage.csv`} download title="导出最近 31 天按模型拆分的用量 CSV">CSV</a>}
              <Button size="sm" variant="danger-ghost" disabled={!!list.locked_by || last} title={last ? "最后一个推理 Key 不能吊销" : "吊销后立即失效"} onClick={() => onRevoke(k.id)}>吊销</Button>
            </div>
          </div>
        ))}
        {list.locked_by && <p className="field-hint">由环境变量 {list.locked_by} 设置，不能在这里修改。</p>}
        {list.from_file && <p className="field-hint">来自数据目录里的 api_key.txt；生成新 Key 后，这个 Key 会一起写进 config.yaml。</p>}
      </div>
    </section>
  );
}

function toLocalInput(sec: number): string {
  const d = new Date(sec * 1000);
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

function KeyLimitDialog({ keyId, item, onClose, onChanged }: { keyId: string; item?: { id: string; masked: string; limits?: KeyLimits }; onClose: () => void; onChanged: () => void }) {
  const { toast, confirm } = useApp();
  const p = item?.limits?.policy;
  const u = item?.limits?.usage ?? {};
  const [name, setName] = useState("");
  const [models, setModels] = useState("");
  const [expires, setExpires] = useState("");
  const [daily, setDaily] = useState("0");
  const [tokens, setTokens] = useState("0");
  const [concurrent, setConcurrent] = useState("0");
  const [rpm, setRpm] = useState("0");
  const [allowedIps, setAllowedIps] = useState("");
  const [billing, setBilling] = useState("");
  const [error, setError] = useState("");

  useEffect(() => {
    if (!keyId) return;
    setName(p?.name ?? "");
    setModels((p?.models ?? []).join(", "));
    setExpires(p?.expires_at ? toLocalInput(p.expires_at) : "");
    setDaily(String(p?.daily_requests ?? 0));
    setTokens(String(p?.total_tokens ?? 0));
    setConcurrent(String(p?.max_concurrent ?? 0));
    setRpm(String(p?.rpm ?? 0));
    setAllowedIps((p?.allowed_ips ?? []).join("\n"));
    setBilling(p?.billing_mode ?? "");
    setError("");
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [keyId]);

  const act = async (action: "set" | "clear" | "reset_usage") => {
    const body: Record<string, unknown> = { id: keyId, action };
    if (action === "set") {
      body.policy = {
        name: name.trim(),
        models: models.split(",").map((s) => s.trim()).filter(Boolean),
        expires_at: expires ? Math.floor(new Date(expires).getTime() / 1000) : 0,
        daily_requests: Math.max(0, parseInt(daily, 10) || 0),
        total_tokens: Math.max(0, parseInt(tokens, 10) || 0),
        max_concurrent: Math.max(0, parseInt(concurrent, 10) || 0),
        rpm: Math.max(0, parseInt(rpm, 10) || 0),
        allowed_ips: allowedIps.split("\n").map((line) => line.trim()).filter(Boolean),
        billing_mode: billing,
      };
    }
    if (action === "reset_usage" && !(await confirm({ title: "重置用量", body: "把这个 Key 的今日请求数、累计请求数和 Token 用量清零？", confirmLabel: "重置", danger: true }))) return;
    try {
      await api("/admin/config/key-policy", { body });
      toast({ set: "已保存限制", clear: "已清除限制", reset_usage: "已重置用量" }[action]);
      onChanged();
      onClose();
    } catch (e) {
      setError(errMessage(e));
    }
  };

  return (
    <Modal open={!!keyId} onClose={onClose} className="dialog" label="Key 限制">
      <form className="modal-form" onSubmit={(e: SyntheticEvent) => { e.preventDefault(); void act("set"); }}>
        <div className="dialog-head"><div><h2 className="t-section">Key 限制</h2><p className="cell-sub mono">{item?.masked} #{keyId}</p></div><IconButton icon="x" label="关闭" onClick={onClose} /></div>
        <div className="dialog-body">
          <p className="t-caption">已用：今日 {fmtNum(u.day_requests)} 次 · 累计 {fmtNum(u.requests)} 次 · {fmtNum(u.tokens)} Token</p>
          <Field label="备注名" htmlFor="kl-name"><input id="kl-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如 CI、同事 A" /></Field>
          <Field label="可用模型" htmlFor="kl-models" hint="逗号分隔，留空表示不限。"><input id="kl-models" className="mono-input" value={models} onChange={(e) => setModels(e.target.value)} placeholder="quick-fast, quick-smart" /></Field>
          <Field label="过期时间" htmlFor="kl-exp" hint="留空表示不过期。"><input id="kl-exp" type="datetime-local" value={expires} onChange={(e) => setExpires(e.target.value)} /></Field>
          <div className="form-row">
            <Field label="每日请求数" htmlFor="kl-daily" hint="0 表示不限。"><input id="kl-daily" type="number" min={0} value={daily} onChange={(e) => setDaily(e.target.value)} /></Field>
            <Field label="总 Token 数" htmlFor="kl-tokens" hint="0 表示不限。"><input id="kl-tokens" type="number" min={0} value={tokens} onChange={(e) => setTokens(e.target.value)} /></Field>
          </div>
          <div className="form-row">
            <Field label="同时进行" htmlFor="kl-concurrent" hint="同一时刻最多几个请求，0 表示不限。"><input id="kl-concurrent" type="number" min={0} value={concurrent} onChange={(e) => setConcurrent(e.target.value)} /></Field>
            <Field label="每分钟请求" htmlFor="kl-rpm" hint="滚动 60 秒内的请求数，0 表示不限。"><input id="kl-rpm" type="number" min={0} value={rpm} onChange={(e) => setRpm(e.target.value)} /></Field>
          </div>
          <Field label="允许的 IP" htmlFor="kl-ips" hint="每行一个 IP 或 CIDR，留空表示不限；按可信代理后的客户端地址判断。">
            <textarea id="kl-ips" className="mono-input" rows={3} value={allowedIps} onChange={(e) => setAllowedIps(e.target.value)} placeholder={"203.0.113.4\n10.0.0.0/8\n2001:db8::/32"} />
          </Field>
          <Field label="计费方式" htmlFor="kl-billing" hint="上游用量：按 Quick 报的用量，含 Quick 自己的提示词和工具。本地计数：按网关数的客户端请求，输入按客户端所用 API 的提示缓存规则拆分，输出用上游数字。决定返回给客户端的 usage 和这个 Key 的用量。">
            <select id="kl-billing" value={billing} onChange={(e) => setBilling(e.target.value)}>
              <option value="">跟随全局 billing_mode</option>
              {BILLING_MODES.map(([m, text]) => <option key={m} value={m}>{text}（{m}）</option>)}
            </select>
          </Field>
          {error && <div className="error-line" role="alert">{error}</div>}
        </div>
        <div className="dialog-foot">
          <Button variant="danger-ghost" onClick={() => void act("reset_usage")}>重置用量</Button>
          <Button onClick={() => void act("clear")} disabled={!p}>清除限制</Button>
          <span className="grow" />
          <Button type="submit" variant="primary">保存</Button>
        </div>
      </form>
    </Modal>
  );
}

/* ───────── password ───────── */

function PasswordCard({ view, onDone, onError }: { view: ConfigView; onDone: () => void; onError: (e: unknown, what: string) => Promise<void> }) {
  const { toast } = useApp();
  const [cur, setCur] = useState("");
  const [next, setNext] = useState("");
  const [confirmPw, setConfirmPw] = useState("");
  const locked = view.admin_password?.locked_by;

  const submit = async (e: SyntheticEvent) => {
    e.preventDefault();
    if (next.length < 12) return toast("新密码至少 12 个字符", "err");
    if (next !== confirmPw) return toast("两次输入的新密码不一致", "err");
    try {
      await api("/admin/config/password", { body: { hash: view.hash, current: cur, new: next } });
      setCur(""); setNext(""); setConfirmPw("");
      toast("密码已修改，其他控制台会话已退出");
      onDone();
    } catch (err) {
      await onError(err, "修改密码");
    }
  };

  return (
    <section className="card">
      <div className="card-head"><div><h2 className="card-title">管理员密码</h2><p className="card-desc">修改后其他已登录的控制台会话会退出。</p></div></div>
      <form className="card-body stack pass-form" onSubmit={submit}>
        {locked && <p className="field-hint">管理员密码由环境变量 {locked} 设置，不能在这里修改。</p>}
        <input id="admin-username" name="username" type="text" value="root" autoComplete="username" readOnly hidden />
        <Field label="当前密码" htmlFor="pw-cur"><input id="pw-cur" type="password" autoComplete="current-password" value={cur} onChange={(e) => setCur(e.target.value)} disabled={!!locked} /></Field>
        <div className="form-row">
          <Field label="新密码" htmlFor="pw-new" hint="至少 12 个字符"><input id="pw-new" type="password" autoComplete="new-password" value={next} onChange={(e) => setNext(e.target.value)} disabled={!!locked} /></Field>
          <Field label="确认新密码" htmlFor="pw-confirm"><input id="pw-confirm" type="password" autoComplete="new-password" value={confirmPw} onChange={(e) => setConfirmPw(e.target.value)} disabled={!!locked} /></Field>
        </div>
        <div className="row-end"><Button type="submit" variant="primary" disabled={!!locked || !cur || !next}>修改密码</Button></div>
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
      <Pill tone="warn">{known?.label ?? "检查失败"}</Pill>
      {known && <span className="t-caption"> {known.hint(u)}</span>}
      {(!known || known.raw) && <span className="t-caption mono"> {u.error}</span>}
    </>
  );
}

const UPDATE_WAIT_MS = 3 * 60 * 1000;

function UpdatePanel({ onApplied }: { onApplied: () => void }) {
  const { toast, confirm } = useApp();
  const [u, setU] = useState<UpdateInfo | null>(null);
  const [checking, setChecking] = useState(false);
  const [progress, setProgress] = useState<{ text: string; tone: "info" | "warn" } | null>(null);

  const check = async (force: boolean) => {
    setChecking(true);
    try {
      setU(await api<UpdateInfo>("/admin/update/check" + (force ? "?force=1" : "")));
    } catch (e) {
      if (!(e instanceof ApiError && e.unauthorized)) setU({ error: "检查失败：" + errMessage(e), error_code: "check_failed" });
    } finally {
      setChecking(false);
    }
  };
  useEffect(() => { void check(false); }, []);

  const blocker = (() => {
    if (!u || u.error || !u.available) return "";
    if (!u.has_package) return `这个版本没有适合 ${u.platform} 的安装包，需要手动更新。`;
    if (!u.can_install) return `没法替换程序文件：${u.install_error || "未知原因"}。用 Docker 部署时请拉取新镜像升级。`;
    if (u.applying) return "正在更新。";
    return "";
  })();
  const canApply = !!u && !!u.available && !!u.has_package && !!u.can_install && !u.applying && !u.error && !progress;

  const apply = async () => {
    if (!u?.latest) return;
    const ok = u.seamless
      ? await confirm({ title: `更新到 ${u.latest}`, body: "无缝更新：新版本接管端口后，旧版本把正在处理的请求跑完再退出；更新期间照常接收新请求。", confirmLabel: "更新" })
      : await confirm({ title: `更新到 ${u.latest}`, body: "更新后会重启：正在处理的请求最多等 60 秒，期间新请求返回 503。", confirmLabel: "更新并重启" });
    if (!ok) return;
    setProgress({ text: "正在下载并校验…", tone: "info" });
    try {
      await api("/admin/update/apply", { body: { tag: u.latest } });
    } catch (e) {
      setProgress(null);
      toast("更新失败：" + errMessage(e), "err");
      void check(true);
      return;
    }
    setProgress({ text: u.seamless ? "已安装，正在交接给新版本…" : "已安装，正在等待进行中的请求结束并重启…", tone: "info" });
    const deadline = Date.now() + UPDATE_WAIT_MS;
    while (Date.now() < deadline) {
      await new Promise((r) => setTimeout(r, 2000));
      try {
        // /healthz needs no session, so it still answers after the restart dropped the sign-in.
        // It names the version only to a signed-in caller: an answer without one means the
        // session did not survive, which only the new process can tell us.
        const data = await (await fetch("/healthz", { cache: "no-store" })).json();
        if (data?.version === u.latest || (data?.status && data.version === undefined)) {
          setProgress({ text: `已更新到 ${u.latest}，页面即将刷新。`, tone: "info" });
          setTimeout(() => location.reload(), 1200);
          return;
        }
      } catch {
        /* the program is between versions; keep waiting */
      }
    }
    setProgress({ text: "等了 3 分钟还没看到新版本。程序可能没有自动重启：请到服务器上确认进程是否在运行，必要时手动启动。", tone: "warn" });
    onApplied();
  };

  return (
    <section className="card" aria-labelledby="upd-title">
      <div className="card-head">
        <div><h2 className="card-title" id="upd-title">版本与更新</h2><p className="card-desc">{u?.checked_at ? `上次检查 ${new Date(u.checked_at * 1000).toLocaleTimeString("zh-CN", { hour12: false })}，结果最多缓存 2 分钟。` : "从 GitHub Releases 检查是否有新版本。"}</p></div>
        <div className="btn-row">
          <Button size="sm" icon="refresh" loading={checking} disabled={!!progress} onClick={() => void check(true)}>检查更新</Button>
          <Button size="sm" variant="primary" disabled={!canApply} onClick={() => void apply()}>一键更新</Button>
        </div>
      </div>
      <div className="card-body">
        {!u ? <div className="skeleton" style={{ height: 52 }} /> : (
          <dl className="kv">
            <dt>当前版本</dt>
            <dd><span className="mono t-strong">{u.current || "-"}</span> {!u.current_known && <span className="t-caption">自编译或未标注版本，无法与发布版本比较</span>}</dd>
            {u.platform && <><dt>平台</dt><dd className="mono">{u.platform}</dd></>}
            {u.error ? (
              <><dt>检查结果</dt><dd><UpdateError u={u} /></dd></>
            ) : u.latest ? (
              <><dt>最新版本</dt><dd>
                <span className="mono t-strong">{u.url && /^https:\/\//i.test(u.url) ? <a href={u.url} target="_blank" rel="noopener noreferrer">{u.latest}</a> : u.latest}</span>{" "}
                {u.available ? <Pill tone="info">有新版本</Pill> : <Pill tone="ok">已是最新</Pill>}
                {u.published_at && <span className="t-caption"> {fmtFullDateTime(Date.parse(u.published_at) / 1000)}</span>}
              </dd></>
            ) : null}
            {blocker && <><dt /><dd className="field-hint">{blocker}</dd></>}
            {u.available && u.notes && <><dt>更新内容</dt><dd><details><summary className="t-caption">展开</summary><pre className="cb-text">{u.notes}</pre></details></dd></>}
            {progress && <><dt>进度</dt><dd><Pill tone={progress.tone === "warn" ? "warn" : "info"}>{progress.text}</Pill></dd></>}
          </dl>
        )}
      </div>
    </section>
  );
}
