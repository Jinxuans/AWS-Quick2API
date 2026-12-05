import { useEffect, useRef, useState } from "react";
import { api, errMessage } from "../api";
import { useApp } from "../store";
import { fmtLatency, fmtNum } from "../format";
import { Button, Field } from "../components/ui";

interface Usage { prompt_tokens: number; completion_tokens: number }
interface Msg { content?: string; reasoning_content?: string; tool_calls?: unknown }
interface Reply {
  error?: { message?: string };
  usage?: Usage;
  choices?: { message?: Msg; delta?: Msg; finish_reason?: string }[];
}

export function Playground() {
  const { toast } = useApp();
  const [models, setModels] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [system, setSystem] = useState("");
  const [user, setUser] = useState("");
  const [stream, setStream] = useState(true);
  const [out, setOut] = useState("");
  const [thinking, setThinking] = useState("");
  const [meta, setMeta] = useState("");
  const [running, setRunning] = useState(false);
  const abort = useRef<AbortController | null>(null);
  const outRef = useRef<HTMLPreElement>(null);

  useEffect(() => {
    api<{ data: { id: string }[] }>("/admin/playground/models").then(
      (r) => {
        const ids = (r.data ?? []).map((m) => m.id);
        setModels(ids);
        setModel((cur) => cur || ids[0] || "");
      },
      (e) => toast("获取模型失败：" + errMessage(e), "err"),
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => { if (outRef.current) outRef.current.scrollTop = outRef.current.scrollHeight; }, [out]);

  const send = async () => {
    if (!model.trim() || !user.trim()) {
      toast("先填模型和用户消息", "err");
      return;
    }
    const messages = [...(system.trim() ? [{ role: "system", content: system.trim() }] : []), { role: "user", content: user }];
    const ctrl = new AbortController();
    abort.current = ctrl;
    setRunning(true);
    setOut("");
    setThinking("");
    setMeta("请求中…");
    const started = performance.now();
    let first = 0;
    let usage: Usage | null = null;
    let finish = "";
    let reqId = "";
    const mark = () => { if (!first) first = performance.now(); };
    const addText = (t: string) => { mark(); setOut((o) => o + t); };
    const addThink = (t: string) => { mark(); setThinking((o) => o + t); };
    try {
      const resp = await fetch("/admin/playground/chat", {
        method: "POST",
        credentials: "same-origin",
        signal: ctrl.signal,
        headers: { "Content-Type": "application/json", "X-Requested-With": "quick2api-ui" },
        body: JSON.stringify({ model: model.trim(), messages, stream, stream_options: stream ? { include_usage: true } : undefined }),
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
              if (ev.error) throw new Error(ev.error.message || "上游错误");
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
      addText((first ? "\n\n" : "") + (aborted ? "[已停止]" : "[错误] " + errMessage(e)));
      finish = finish || (aborted ? "stopped" : "error");
    } finally {
      const parts = [];
      if (reqId) parts.push(reqId);
      parts.push(`首字 ${first ? fmtLatency(first - started) : "--"}`, `总计 ${fmtLatency(performance.now() - started)}`);
      if (finish) parts.push(`结束 ${finish}`);
      if (usage) parts.push(`Token 入 ${fmtNum((usage as Usage).prompt_tokens)} / 出 ${fmtNum((usage as Usage).completion_tokens)}`);
      setMeta(parts.join(" · "));
      setRunning(false);
      abort.current = null;
    }
  };

  return (
    <>
      <p className="page-sub">用管理员会话直接发一轮对话，不需要推理 Key。请求会计入统计和日志。</p>
      <div className="split split-even">
        <section className="card">
          <div className="card-head"><h2 className="card-title">请求</h2></div>
          <div className="card-body stack">
            <Field label="模型" htmlFor="pg-model">
              <input id="pg-model" list="pg-models" value={model} onChange={(e) => setModel(e.target.value)} placeholder="例如 quick-smart(high)" spellCheck={false} />
              <datalist id="pg-models">{models.map((m) => <option key={m} value={m} />)}</datalist>
            </Field>
            <Field label="系统提示（可选）" htmlFor="pg-system"><textarea id="pg-system" rows={3} value={system} onChange={(e) => setSystem(e.target.value)} /></Field>
            <Field label="用户消息" htmlFor="pg-user"><textarea id="pg-user" rows={7} value={user} onChange={(e) => setUser(e.target.value)} onKeyDown={(e) => { if ((e.ctrlKey || e.metaKey) && e.key === "Enter" && !running) void send(); }} /></Field>
            <div className="row-between">
              <label className="check"><input type="checkbox" checked={stream} onChange={(e) => setStream(e.target.checked)} />流式输出</label>
              <div className="btn-row">
                <Button disabled={!running} icon="stop" onClick={() => abort.current?.abort()}>停止</Button>
                <Button variant="primary" icon="send" loading={running} onClick={() => void send()}>发送（Ctrl+Enter）</Button>
              </div>
            </div>
          </div>
        </section>
        <section className="card">
          <div className="card-head"><div><h2 className="card-title">回复</h2><p className="card-desc mono">{meta || "--"}</p></div></div>
          <div className="card-body stack">
            {thinking && (
              <details className="think" open>
                <summary>思考过程</summary>
                <pre>{thinking}</pre>
              </details>
            )}
            <pre className="reply" ref={outRef} aria-live="polite">{out || <span className="t-muted">回复会显示在这里。</span>}</pre>
          </div>
        </section>
      </div>
    </>
  );
}
