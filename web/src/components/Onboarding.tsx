import { useEffect, useState } from "react";
import { api, errMessage } from "../api";
import { useApp } from "../store";
import { t } from "../i18n";
import { rich } from "./KeyParts";
import { Button, Segmented, copyText } from "./ui";

/* ───────── wire types ───────── */

interface KeyRef {
  id: string;
  masked: string;
}

interface OnboardingView {
  base_url: string;
  key: { id: string; masked: string };
  models: string[];
  snippets: {
    claude_code: { env: Record<string, string>; settings_json: string };
    codex: { config_toml: string };
    openai: { base_url: string; model: string; api_key: string };
    ccswitch: { import_url: string };
  };
}

type ClientApp = "claude" | "codex" | "openai" | "ccswitch";

const APPS: { value: ClientApp; label: string }[] = [
  { value: "claude", label: "Claude Code" },
  { value: "codex", label: "Codex CLI" },
  { value: "openai", label: t("OpenAI 兼容") },
  { value: "ccswitch", label: "CC Switch" },
];

/* ───────── snippets ───────── */

function envText(env: Record<string, string>): string {
  return Object.entries(env)
    .map(([k, v]) => `${k}=${v}`)
    .join("\n");
}

function snippetText(view: OnboardingView, app: ClientApp): string {
  const s = view.snippets;
  switch (app) {
    case "claude":
      return `${t("# 环境变量")}\n${envText(s.claude_code.env)}\n\n# ~/.claude/settings.json\n${s.claude_code.settings_json}`;
    case "codex":
      return s.codex.config_toml;
    case "openai":
      return `base_url: ${s.openai.base_url}\napi_key: ${s.openai.api_key}\nmodel: ${s.openai.model}`;
    case "ccswitch":
      return s.ccswitch.import_url || t("点「复制」生成带 Key 的 CC Switch 导入链接。");
  }
}

/** The display form keeps the key masked; the placeholder is what the server sent. */
function maskedText(view: OnboardingView, app: ClientApp): string {
  return snippetText(view, app).replaceAll("{{API_KEY}}", view.key.masked);
}

export function OnboardingSection({ keys }: { keys: KeyRef[] }) {
  const { toast } = useApp();
  const [selected, setSelected] = useState(keys[0]?.id ?? "");
  const [app, setApp] = useState<ClientApp>("claude");
  const [view, setView] = useState<OnboardingView | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!selected) {
      setView(null);
      return;
    }
    let alive = true;
    setError("");
    api<OnboardingView>(`/admin/onboarding?key=${encodeURIComponent(selected)}`)
      .then((data) => {
        if (alive) setView(data);
      })
      .catch((e) => {
        if (alive) {
          setView(null);
          setError(errMessage(e));
        }
      });
    return () => {
      alive = false;
    };
  }, [selected]);

  async function copy() {
    if (!view) return;
    setBusy(true);
    setError("");
    try {
      // The secret only leaves the server for an explicit copy: the read-only
      // view above carries a placeholder and the key stays masked on screen.
      const full = await api<OnboardingView>("/admin/onboarding", { body: { id: selected } });
      const ok = await copyText(snippetText(full, app));
      toast(ok ? t("已复制，含完整 Key") : t("剪贴板不可用，请手动选择文本复制"), ok ? "ok" : "err");
    } catch (e) {
      setError(errMessage(e));
      toast(t("复制失败：{error}", { error: errMessage(e) }), "err");
    } finally {
      setBusy(false);
    }
  }

  if (keys.length === 0) {
    return null;
  }

  return (
    <section className="card">
      <div className="card-head">
        <div>
          <h2 className="card-title">{t("客户端接入")}</h2>
          <p className="card-desc">
            {t("为选定的推理 Key 生成可直接粘贴的客户端配置。Key 在页面上始终打码，只有点「复制」时才取完整值。")}
          </p>
        </div>
        <select className="select sm" aria-label={t("选择 Key")} value={selected} onChange={(e) => setSelected(e.target.value)}>
          {keys.map((k) => (
            <option key={k.id} value={k.id}>
              {k.masked} #{k.id}
            </option>
          ))}
        </select>
      </div>
      <div className="card-body">
        {error && <p className="field-hint">{error}</p>}
        {view && (
          <>
            <p className="field-hint">
              {rich(t("基础地址 {url} · 可用模型 {models}"), {
                url: <span className="mono">{view.base_url}</span>,
                models: <span className="mono">{view.models.length ? view.models.join(", ") : t("（该 Key 无可用模型）")}</span>,
              })}
            </p>
            <Segmented value={app} options={APPS} onChange={setApp} label={t("客户端")} />
            <pre className="cb-text">{maskedText(view, app)}</pre>
            <div className="copy-row">
              <Button size="sm" variant="primary" loading={busy} onClick={() => void copy()}>
                {t("复制配置")}
              </Button>
              <span className="field-hint">
                {app === "ccswitch" ? t("CC Switch 会直接导入 provider。") : t("复制的内容里包含完整 Key，请按需分发。")}
              </span>
            </div>
          </>
        )}
        {!view && !error && <p className="field-hint">{t("正在读取…")}</p>}
      </div>
    </section>
  );
}
