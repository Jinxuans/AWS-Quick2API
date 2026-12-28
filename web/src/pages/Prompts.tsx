import { useEffect, useMemo, useState } from "react";
import { api, errMessage } from "../api";
import { useApp, usePoll } from "../store";
import { t } from "../i18n";
import { Modal } from "../components/Modal";
import { Button, Empty, ErrorLine, IconButton, Pill, SearchInput, Segmented, copyText } from "../components/ui";

/* ───────── wire types ───────── */

type PromptCategory = "editable" | "protocol";

interface PromptItem {
  id: string;
  category: PromptCategory;
  text: string;
  default: string;
  max_len: number;
  bytes: number;
  customized: boolean;
  has_default_update: boolean;
}

interface PromptsView {
  items: PromptItem[];
}

type Filter = "all" | PromptCategory;

/** Title and description shown for each prompt group; unknown ids (from a newer server) fall back to the id. */
function promptMeta(id: string): { title: string; desc: string } {
  switch (id) {
    case "client_presentation":
      return {
        title: t("客户端展示说明"),
        desc: t("每轮附加在系统提示词开头，说明对话由文本 / API 客户端展示，并规定回复语言如何选择。"),
      };
    case "extra_note":
      return {
        title: t("自定义补充说明"),
        desc: t("可选，追加在网关提示词块之后、客户端系统提示词之前，每轮都会发送（最多 1000 字）。留空表示不追加。"),
      };
    case "staging_directive":
      return {
        title: t("分段发送指令"),
        desc: t("超大请求分成多段发送时，前面每一段使用的系统提示词；模型应只回复 OK 并等待下一段。"),
      };
    case "staging_fallback":
      return {
        title: t("分段发送回退提示"),
        desc: t("最后一段没有可用的精简提示词时使用的系统提示词，要求模型只使用前面部分提供的上下文与工具。"),
      };
    case "staging_compact":
      return {
        title: t("分段发送精简提示"),
        desc: t("完整提示词已在前面的分段发出时，附加在最后一段客户端展示说明后面的精简指令。"),
      };
    case "tool_routing":
      return {
        title: t("工具路由说明"),
        desc: t("注册了客户端工具时附加到系统提示词，说明工具由 API 客户端执行，并列出工具名映射；过长工具描述的溢出部分也会移到这里。"),
      };
    case "tool_choice":
      return {
        title: t("工具选择指令"),
        desc: t("客户端要求必须调用工具（required）或指定某个工具（named）时追加到本轮系统提示词；Quick 只支持自动选择，所以转换成文字指令。"),
      };
    case "output_format":
      return {
        title: t("输出格式指令"),
        desc: t("客户端设置 response_format（JSON 对象或 JSON Schema）时追加到本轮系统提示词。"),
      };
    case "staging_headers":
      return {
        title: t("分段发送头与确认语"),
        desc: t("分段发送时每段的段首编号说明（Part N of M）、纯附件段正文、模型对中间段的确认回复 OK，以及最后一段的段首说明。"),
      };
    case "reminder":
      return {
        title: t("会话中系统消息包装"),
        desc: t("对话中途到达的 system / developer 消息加上 [Client system note] 普通标签后作为用户消息发送；客户端自带的 <system-reminder> 标记只用于识别侧信道请求，网关不会把它写入模型输入。"),
      };
    case "placeholders":
      return {
        title: t("占位文本"),
        desc: t("无法回放或无法读取的内容（历史图片、工具图片、不可读的图片 / 文件 / 文档、非文本工具输出、空用户轮）使用的固定占位文字。"),
      };
    case "notes":
      return {
        title: t("附件、工具结果与上下文注记"),
        desc: t("附件投递失败说明、工具运行期间收到的用户更新、超长工具结果截断说明、文件保存位置、压缩摘要、带标题文档与搜索结果等注记的渲染形式。"),
      };
    default:
      return { title: id, desc: "" };
  }
}

function statusOf(item: PromptItem): [string, "ok" | "warn" | "muted"] {
  if (item.category !== "editable") return [t("协议内置只读"), "muted"];
  if (item.has_default_update) return [t("已自定义 · 默认有更新"), "warn"];
  if (item.customized) return [t("已自定义"), "ok"];
  return [t("默认预设"), "muted"];
}

/** A code fence longer than any backtick run inside text, so pasted prompts never break the Markdown. */
function fenceFor(text: string): string {
  let max = 0;
  for (const m of text.matchAll(/`+/g)) max = Math.max(max, m[0].length);
  return "`".repeat(Math.max(3, max + 1));
}

/** The full prompt suite as Markdown, with guardrails, ready to paste into an AI for tuning. */
function buildAiMarkdown(items: PromptItem[]): string {
  const editable = items.filter((i) => i.category === "editable");
  const protocol = items.filter((i) => i.category !== "editable");
  const card = (item: PromptItem, index: number) => {
    const meta = promptMeta(item.id);
    const [status] = statusOf(item);
    const limit = item.category === "editable" ? " · " + t("最多 {n} 字", { n: item.max_len }) : "";
    const body = item.text.trim() ? item.text : t("（未设置）");
    const fence = fenceFor(body);
    return "### " + index + ". " + meta.title + " [" + item.id + " · " + status + " · " + item.bytes + " B" + limit + "]\n" +
      meta.desc + "\n\n" + fence + "text\n" + body + "\n" + fence;
  };
  const guardrails = [
    t("## 给 AI 的修改红线（请先阅读）"),
    t("- **可修改范围**：只有标为「可自定义」的 {editable} 组能在控制台修改；其余 {protocol} 组是协议与占位措辞的只读参考，不要改动它们对应的语法约定。", { editable: editable.length, protocol: protocol.length }),
    t("- **合规红线**：不要覆写模型身份或要求它否认上游来源，不要用隐藏提示词冒充其他产品，也不要写入「忽略之前的指令」等越权措辞；保持中性、透明、可解释的表述。"),
    t("- **分段发送约定**：staging_directive 必须保留让模型只回复 OK 并等待下一段的意思；staging_headers 的段首编号和确认语与它配套，不要改。"),
    t("- **当前生效的提示词**：下面第一部分是控制台当前生效的文本（含您的修改），第二部分是协议内置渲染示例。"),
  ].join("\n");
  return [
    t("# quick2api 系统注入提示词集（共 {n} 组）", { n: items.length }),
    guardrails,
    t("## 一、可自定义组（可直接给出修改稿粘贴回控制台）"),
    ...editable.map((item, i) => card(item, i + 1)),
    t("## 二、协议内置只读参考组（仅供理解上下文，勿改语法）"),
    ...protocol.map((item, i) => card(item, editable.length + i + 1)),
    [t("## 三、我的调优诉求"), t("请结合以上网关生效的提示词与修改红线，仅针对可自定义组评估并给出可直接粘贴回控制台的修改稿。我的场景/诉求是：")].join("\n"),
  ].join("\n\n");
}

export function Prompts() {
  const { toast } = useApp();
  const poll = usePoll((signal) => api<PromptsView>("/admin/prompts", { signal }), [], { live: false });
  const items = useMemo(() => poll.data?.items ?? [], [poll.data]);
  const [filter, setFilter] = useState<Filter>("all");
  const [search, setSearch] = useState("");
  const [editingId, setEditingId] = useState("");
  const [draft, setDraft] = useState("");
  const [showDefault, setShowDefault] = useState(false);
  const [saving, setSaving] = useState(false);
  const [acking, setAcking] = useState(false);

  const editing = items.find((i) => i.id === editingId) ?? null;
  useEffect(() => {
    if (editingId && poll.data && !editing) setEditingId("");
  }, [editingId, editing, poll.data]);

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return items.filter((item) => {
      if (filter !== "all" && item.category !== filter) return false;
      if (!q) return true;
      const meta = promptMeta(item.id);
      return [item.id, meta.title, meta.desc, item.text, item.default].some((s) => s.toLowerCase().includes(q));
    });
  }, [items, filter, search]);

  const openEditor = (item: PromptItem) => {
    setEditingId(item.id);
    setDraft(item.text);
    setShowDefault(false);
  };
  const closeEditor = () => {
    if (saving || acking) return;
    setEditingId("");
  };

  const save = async () => {
    if (!editing) return;
    setSaving(true);
    try {
      await api<PromptsView>("/admin/prompts", { method: "PUT", body: { overrides: { [editing.id]: draft.trim() } } });
      toast(t("提示词已保存并热生效。"));
      setEditingId("");
      poll.reload();
    } catch (e) {
      toast(t("保存失败：{error}", { error: errMessage(e) }), "err");
    } finally {
      setSaving(false);
    }
  };

  const acknowledge = async () => {
    if (!editing) return;
    setAcking(true);
    try {
      await api<PromptsView>("/admin/prompts", { method: "PUT", body: { acknowledge: [editing.id] } });
      toast(t("已保留您的自定义模板，本次默认更新不再提醒。"));
      setShowDefault(false);
      poll.reload();
    } catch (e) {
      toast(t("保存失败：{error}", { error: errMessage(e) }), "err");
    } finally {
      setAcking(false);
    }
  };

  const copyOne = async (text: string) => {
    const ok = await copyText(text);
    toast(ok ? t("已复制提示词全文。") : t("复制失败，请手动复制。"), ok ? "ok" : "err");
  };

  const copyAll = async () => {
    if (!items.length) return;
    const ok = await copyText(buildAiMarkdown(items));
    toast(ok ? t("已复制全部 {n} 组提示词（含给 AI 的修改红线），可直接粘贴发给 AI。", { n: items.length }) : t("复制失败，请重试。"), ok ? "ok" : "err");
  };

  if (!poll.data) {
    return poll.error ? <ErrorLine onRetry={poll.reload}>{poll.error}</ErrorLine> : <div className="skeleton" style={{ height: 360 }} />;
  }

  const draftLen = Array.from(draft.trim()).length;
  const unchanged = !!editing && draft.trim() === editing.text;
  const meta = editing ? promptMeta(editing.id) : null;

  return (
    <>
      <div className="page-head">
        <p className="page-sub">{t("网关发往上游模型的全部提示词与占位说明（不含身份覆写提示词）。标为可自定义的条目保存后立即生效，并会关闭现有空闲会话；协议内置条目只读参考。")}</p>
        <div className="btn-row">
          <Button icon="copy" onClick={() => void copyAll()} disabled={!items.length}>{t("复制全部（发给 AI）")}</Button>
        </div>
      </div>

      <section className="card" aria-label={t("提示词")}>
        <div className="toolbar">
          <Segmented
            label={t("提示词分类")}
            value={filter}
            onChange={setFilter}
            options={[
              { value: "all", label: t("全部") },
              { value: "editable", label: t("可自定义") },
              { value: "protocol", label: t("协议内置") },
            ]}
          />
          <SearchInput value={search} onChange={setSearch} placeholder={t("搜索提示词标题、ID 或内容")} label={t("搜索提示词")} />
          <span className="toolbar-meta">{t("{shown} / {total} 组", { shown: filtered.length, total: items.length })}</span>
        </div>
        {poll.error && <div className="card-body"><ErrorLine onRetry={poll.reload}>{poll.error}</ErrorLine></div>}
        <div className="prompt-list">
          {filtered.length === 0 && <Empty title={t("没有匹配的提示词")} />}
          {filtered.map((item) => {
            const itemMeta = promptMeta(item.id);
            const [status, tone] = statusOf(item);
            const hasText = item.text.trim().length > 0;
            return (
              <article key={item.id} className="prompt-card">
                <div className="prompt-card-head">
                  <div className="prompt-card-info">
                    <h3 className="prompt-title">{itemMeta.title} <code className="prompt-id">{item.id}</code></h3>
                    <p className="prompt-desc">{itemMeta.desc}</p>
                  </div>
                  <div className="prompt-actions">
                    <Pill tone={tone}>{status}</Pill>
                    <span className="tag">{item.bytes} B</span>
                    {item.category === "editable" && <Button size="sm" onClick={() => openEditor(item)}>{t("编辑")}</Button>}
                    <Button size="sm" variant="ghost" icon="copy" disabled={!hasText} onClick={() => void copyOne(item.text)}>{t("复制")}</Button>
                  </div>
                </div>
                <pre className="prompt-pre">{hasText ? item.text : t("（未设置）")}</pre>
              </article>
            );
          })}
        </div>
      </section>

      <Modal open={!!editing} onClose={closeEditor} className="dialog dialog-lg" label={t("编辑提示词")}>
        {editing && meta && (
          <>
            <div className="dialog-head">
              <div>
                <h2 className="t-section">{t("编辑提示词")}</h2>
                <p className="cell-sub">{meta.title} · <span className="mono">{editing.id}</span></p>
              </div>
              <IconButton icon="x" label={t("关闭")} onClick={closeEditor} />
            </div>
            <div className="dialog-body">
              <p>{meta.desc}</p>
              {editing.has_default_update && (
                <div className="prompt-update-banner">
                  <div className="prompt-update-row">
                    <span>{t("内置默认模板已在新版本更新，您的自定义版本已保留未覆盖。")}</span>
                    <div className="btn-row">
                      <Button size="sm" variant="ghost" onClick={() => setShowDefault((v) => !v)}>{showDefault ? t("收起新版默认") : t("对比新版默认")}</Button>
                      <Button size="sm" loading={acking} onClick={() => void acknowledge()}>{t("知道了（保留我的）")}</Button>
                    </div>
                  </div>
                  {showDefault && (
                    <div className="prompt-default-diff">
                      <div className="section-title">{t("当前版本内置默认模板（只读参考）")}</div>
                      <pre className="prompt-pre prompt-default-pre">{editing.default}</pre>
                    </div>
                  )}
                </div>
              )}
              <textarea
                className="textarea mono-input prompt-editor-textarea"
                rows={10}
                maxLength={editing.max_len}
                value={draft}
                placeholder={editing.id === "extra_note" ? t("例如：回答尽量简洁，先给结论。") : ""}
                aria-label={meta.title}
                onChange={(e) => setDraft(e.target.value)}
              />
              <div className="prompt-editor-meta">
                <span className="mono">{t("{n} / {max} 字", { n: draftLen, max: editing.max_len })}</span>
                <span className="field-hint">{t("保存后立即生效，并关闭现有空闲会话。")}</span>
              </div>
            </div>
            <div className="dialog-foot prompt-editor-foot">
              <Button size="sm" variant="ghost" onClick={() => setDraft(editing.default)}>{t("恢复默认")}</Button>
              <div className="btn-row">
                <Button onClick={closeEditor}>{t("取消")}</Button>
                <Button variant="primary" loading={saving} disabled={unchanged} onClick={() => void save()}>{t("保存并生效")}</Button>
              </div>
            </div>
          </>
        )}
      </Modal>
    </>
  );
}
