import { useEffect, useRef, useState } from "react";
import { api, errMessage } from "../api";
import { useApp } from "../store";
import { fmtLatency, fmtNum } from "../format";
import { useRequestLink } from "../requestLink";
import { t } from "../i18n";
import { Button, Field } from "../components/ui";

interface Usage { prompt_tokens: number; completion_tokens: number }
interface Msg { content?: string; reasoning_content?: string; tool_calls?: unknown }
interface Reply {
  error?: { message?: string };
  usage?: Usage;
  choices?: { message?: Msg; delta?: Msg; finish_reason?: string }[];
}
interface Model { id: string; max_reasoning_effort?: string }
/** What the reply card's head reports about the last turn. */
interface Outcome { id: string; text: string }

/** Quick's thinking efforts, weakest first; a model runs those up to its max_reasoning_effort. */
const EFFORTS = [
  { value: "off", label: t("关闭思考") },
  { value: "low", label: "low" },
  { value: "medium", label: "medium" },
  { value: "high", label: "high" },
  { value: "max", label: "max" },
];

function effortsFor(m?: Model) {
  const top = EFFORTS.findIndex((e) => e.value === m?.max_reasoning_effort);
  return top < 0 ? EFFORTS : EFFORTS.slice(0, top + 1);
}

export function Playground() {
  const { toast } = useApp();
  const link = useRequestLink();
  const [models, setModels] = useState<Model[]>([]);
  const [model, setModel] = useState("");
  const [effort, setEffort] = useState("off");
  const [system, setSystem] = useState("");
  const [user, setUser] = useState("");
  const [stream, setStream] = useState(true);
  const [out, setOut] = useState("");
  const [thinking, setThinking] = useState("");
  const [outcome, setOutcome] = useState<Outcome | null>(null);
  const [running, setRunning] = useState(false);
  const abort = useRef<AbortController | null>(null);
  const outRef = useRef<HTMLPreElement>(null);

  useEffect(() => {
    api<{ data: Model[] }>("/admin/playground/models").then(
      (r) => {
        const list = r.data ?? [];
        setModels(list);
        setModel((cur) => cur || list[0]?.id || "");
      },
      (e) => toast(t("获取模型失败：{error}", { error: errMessage(e) }), "err"),
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => { if (outRef.current) outRef.current.scrollTop = outRef.current.scrollHeight; }, [out]);

  const efforts = effortsFor(models.find((m) => m.id === model));
  const pickModel = (id: string) => {
    setModel(id);
    const allowed = effortsFor(models.find((m) => m.id === id));
    if (!allowed.some((e) => e.value === effort)) setEffort(allowed[allowed.length - 1].value);
  };

  const send = async () => {
    if (!model || !user.trim()) {
      toast(t("先选模型、填用户消息"), "err");
      return;
    }
    const messages = [...(system.trim() ? [{ role: "system", content: system.trim() }] : []), { role: "user", content: user }];
    const ctrl = new AbortController();
    abort.current = ctrl;
    setRunning(true);
    setOut("");
    setThinking("");
    setOutcome(null);
    const started = performance.now();
    let first = 0;
    let usage: Usage | null = null;
    let finish = "";
    let reqId = "";
    // Only text the model produced starts the first-token clock.
    const mark = () => { if (!first) first = performance.now(); };
    const addText = (s: string) => { if (!s) return; mark(); setOut((o) => o + s); };
    const addThink = (s: string) => { if (!s) return; mark(); setThinking((o) => o + s); };
    try {
      const resp = await fetch("/admin/playground/chat", {
        method: "POST",
        credentials: "same-origin",
        signal: ctrl.signal,
        headers: { "Content-Type": "application/json", "X-Requested-With": "quick2api-ui" },
        body: JSON.stringify({
          model,
          messages,
          stream,
          stream_options: stream ? { include_usage: true } : undefined,
          reasoning_effort: effort === "off" ? undefined : effort,
        }),
      });
      reqId = resp.headers.get("X-Request-Id") ?? "";
      if (!resp.ok || !stream) {
        const data: Reply | null = await resp.json().catch(() => null);
        if (!resp.ok || !data) throw new Error(data?.error?.message || `HTTP ${resp.status}`);
        const choice = data.choices?.[0];
        const msg = choice?.message ?? {};
        if (msg.reasoning_content) addThink(msg.reasoning_content);
        addText(msg.content || (msg.tool_calls ? JSON.stringify(msg.tool_calls, null, 2) : ""));
        usage = data.usage ?? null;
        finish = choice?.finish_reason ?? "";
      } else {
        const reader = resp.body!.getReader();
        const decoder = new TextDecoder();
        let buf = "";
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += decoder.decode(value, { stream: true });
          let cut: number;
          while ((cut = buf.indexOf("\n\n")) >= 0) {
            const block = buf.slice(0, cut);
            buf = buf.slice(cut + 2);
            for (const line of block.split("\n")) {
              if (!line.startsWith("data: ") || line === "data: [DONE]") continue;
              let ev: Reply;
              try { ev = JSON.parse(line.slice(6)); } catch { continue; }
              if (ev.error) throw new Error(ev.error.message || t("上游错误"));
              if (ev.usage) usage = ev.usage;
              const choice = ev.choices?.[0];
              if (!choice) continue;
              const delta = choice.delta ?? {};
              if (delta.reasoning_content) addThink(delta.reasoning_content);
              if (delta.content) addText(delta.content);
              if (delta.tool_calls) addText(JSON.stringify(delta.tool_calls));
              if (choice.finish_reason) finish = choice.finish_reason;
            }
          }
        }
      }
    } catch (e) {
      const aborted = e instanceof DOMException && e.name === "AbortError";
      setOut((o) => o + (o ? "\n\n" : "") + (aborted ? t("[已停止]") : t("[错误] {error}", { error: errMessage(e) })));
      finish = finish || (aborted ? "stopped" : "error");
    } finally {
      const parts = [];
      // Without streaming the whole reply arrives at once: there is no first token to time.
      if (stream) parts.push(t("首字 {time}", { time: first ? fmtLatency(first - started) : "--" }));
      parts.push(t("总计 {time}", { time: fmtLatency(performance.now() - started) }));
      if (finish) parts.push(t("结束 {reason}", { reason: finish }));
      if (usage) parts.push(t("Token 入 {input} / 出 {output}", { input: fmtNum((usage as Usage).prompt_tokens), output: fmtNum((usage as Usage).completion_tokens) }));
      setOutcome({ id: reqId, text: parts.join(" · ") });
      setRunning(false);
      abort.current = null;
    }
  };

  return (
    <>
      <div className="page-head">
        <p className="page-sub">{t("用管理员会话直接发一轮对话，不需要推理 Key。请求会计入统计和日志。")}</p>
      </div>
      <div className="split split-even pg-split">
        <section className="card">
          <div className="card-head"><h2 className="card-title">{t("请求")}</h2></div>
          <div className="card-body stack">
            <div className="form-row">
              <Field label={t("模型")} htmlFor="pg-model">
                <select id="pg-model" value={model} onChange={(e) => pickModel(e.target.value)} disabled={!models.length}>
                  {!models.length && <option value="">{t("没有可用的模型")}</option>}
                  {models.map((m) => <option key={m.id} value={m.id}>{m.id}</option>)}
                </select>
              </Field>
              <Field label={t("思考强度")} htmlFor="pg-effort">
                <select id="pg-effort" value={effort} onChange={(e) => setEffort(e.target.value)}>
                  {efforts.map((e) => <option key={e.value} value={e.value}>{e.label}</option>)}
                </select>
              </Field>
            </div>
            <Field label={t("系统提示（可选）")} htmlFor="pg-system"><textarea id="pg-system" rows={3} value={system} onChange={(e) => setSystem(e.target.value)} /></Field>
            <Field label={t("用户消息")} htmlFor="pg-user" hint={t("Ctrl + Enter 发送")}>
              <textarea id="pg-user" rows={7} value={user} onChange={(e) => setUser(e.target.value)} onKeyDown={(e) => { if ((e.ctrlKey || e.metaKey) && e.key === "Enter" && !running) void send(); }} />
            </Field>
            <div className="pg-actions">
              <label className="check"><input type="checkbox" checked={stream} onChange={(e) => setStream(e.target.checked)} />{t("流式输出")}</label>
              <div className="btn-row">
                <Button disabled={!running} icon="stop" onClick={() => abort.current?.abort()}>{t("停止")}</Button>
                <Button variant="primary" icon="send" loading={running} disabled={!model} aria-keyshortcuts="Control+Enter" onClick={() => void send()}>{t("发送")}</Button>
              </div>
            </div>
          </div>
        </section>
        <section className="card">
          <div className="card-head">
            <div>
              <h2 className="card-title">{t("回复")}</h2>
              <p className="card-desc mono">
                {outcome ? (
                  <>
                    {outcome.id && (link.enabled
                      ? <button type="button" className="req-link" title={t("打开这次请求的详情：哪个账号接的、各阶段耗时和记录的对话")} onClick={() => link.open(outcome.id)}>{outcome.id}</button>
                      : outcome.id)}
                    {outcome.id && " · "}
                    {outcome.text}
                  </>
                ) : running ? t("请求中…") : t("还没有发送")}
              </p>
            </div>
          </div>
          <div className="card-body stack">
            {thinking && (
              <details className="think" open>
                <summary>{t("思考过程")}</summary>
                <pre>{thinking}</pre>
              </details>
            )}
            <pre className="reply" ref={outRef} aria-live="polite">{out || <span className="t-muted">{t("回复会显示在这里。")}</span>}</pre>
          </div>
        </section>
      </div>
    </>
  );
}
