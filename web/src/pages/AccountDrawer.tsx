import { useEffect, useRef, useState } from "react";
import { api, errMessage } from "../api";
import { useApp, usePoll } from "../store";
import type { Account, AccountUseResponse, Metrics, ReconcileResponse } from "../types";
import {
  COOLDOWN_LABEL, STATE_HINT, accountName, fmtClock, fmtCompact, fmtDuration, fmtFullDateTime, fmtLatency, fmtMs, fmtNum, formatPlan, pct, shortAccountId,
} from "../format";
import { Drawer } from "../components/Modal";
import { Button, ErrorLine, IconButton, Meter, StateBadge, useNow } from "../components/ui";
import { ProxyDialog } from "./ProxyDialog";

type Probe = { ok: boolean; ip?: string; latency?: number; error?: string };

export function AccountDrawer({ id, onClose, onChanged }: { id: string; onClose: () => void; onChanged: () => void }) {
  return (
    <Drawer open={!!id} onClose={onClose} label="账号详情">
      {id && <Body id={id} onClose={onClose} onChanged={onChanged} />}
    </Drawer>
  );
}

function Body({ id, onClose, onChanged }: { id: string; onClose: () => void; onChanged: () => void }) {
  const { toast, confirm } = useApp();
  const detail = usePoll((signal) => api<{ account: Account }>("/admin/accounts/detail?id=" + encodeURIComponent(id), { signal }).then((r) => r.account), [id]);
  const usage = usePoll((signal) => api<Metrics>("/admin/metrics", { signal }), []);
  const byModel = usePoll((signal) => api<AccountUseResponse>("/admin/usage/accounts?limit=1&account_id=" + encodeURIComponent(id), { signal }).then((r) => r.accounts[0] ?? null), [id]);
  const recon = usePoll((signal) => api<ReconcileResponse>("/admin/usage/reconcile?limit=1&account_id=" + encodeURIComponent(id), { signal }).then((r) => ({ min: r.min_windows, row: r.accounts[0] ?? null })), [id]);
  const [probe, setProbe] = useState<Probe | null>(null);
  const [busy, setBusy] = useState("");
  const [proxyOpen, setProxyOpen] = useState(false);
  const fetchedAt = useRef(Date.now());
  const now = useNow(1000);

  const a = detail.data;
  // The cooldown counts down from the moment this reading arrived.
  useEffect(() => { fetchedAt.current = Date.now(); }, [detail.data]);

  const run = async (key: string, fn: () => Promise<void>, ok?: string) => {
    setBusy(key);
    try {
      await fn();
      if (ok) toast(ok);
      detail.reload();
      onChanged();
    } catch (e) {
      toast(errMessage(e), "err");
    } finally {
      setBusy("");
    }
  };

  // "Clean now" runs in the background on the gateway. While anything holds
  // the account's device records, poll faster so the numbers move, and say
  // how a cleanup went once it ends.
  const working = !!a?.outposts_busy;
  const removedNow = a?.outposts?.removed ?? 0;
  const cleanFrom = useRef<number | null>(null);
  const cleanSeen = useRef(false);
  const reload = detail.reload;
  useEffect(() => {
    if (!working) return;
    const timer = setInterval(reload, 2000);
    return () => clearInterval(timer);
  }, [working, reload]);
  useEffect(() => {
    if (working || !cleanSeen.current || cleanFrom.current === null) return;
    toast(`设备记录清理结束，已清理 ${fmtNum(removedNow - cleanFrom.current)} 条`);
    cleanFrom.current = null;
    cleanSeen.current = false;
  }, [working, removedNow, toast]);

  if (!a) {
    return (
      <>
        <div className="drawer-head">
          <h2 className="t-section">账号详情</h2>
          <IconButton icon="x" label="关闭" onClick={onClose} />
        </div>
        <div className="drawer-body">
          {detail.error ? <ErrorLine onRetry={detail.reload}>{detail.error}</ErrorLine> : <div className="skeleton" style={{ height: 160 }} />}
        </div>
      </>
    );
  }

  const q = a.quota;
  const cooldown = Math.max(0, a.cooldown_remaining_sec - Math.floor((now - fetchedAt.current) / 1000));
  const mine = usage.data?.by_account.find((u) => u.account_id === a.id);
  const plan = formatPlan(q);
  const cs = a.cloud_skills;
  const op = a.outposts;
  const globalProxy = !!a.proxy?.endsWith("(global)");

  const cleanNow = async () => {
    const ok = await confirm({
      title: "清理设备记录",
      body: `${op ? `上次读取时有 ${fmtNum(op.removable)} 条可清理。` : "还没读取过，会先读取再清理。"}会删除这个账号里离线超过 1 小时的网关设备和空记录；官方客户端、在线设备、其他名字的记录和本网关仍在用的会话不会动。每条约 2 秒，在后台进行，关掉本页也会继续。${op?.dry_run ? "自动清理现在是 dry-run，只统计不删除，但这里的手动清理会真的删除。" : ""}`,
      confirmLabel: "开始清理",
      danger: true,
    });
    if (!ok) return;
    cleanFrom.current = op?.removed ?? 0;
    await run("outposts-clean", async () => {
      await api("/admin/accounts/outposts/clean", { body: { id: a.id } });
      cleanSeen.current = true;
    }, "已开始清理，在后台进行");
  };

  return (
    <>
      <div className="drawer-head">
        <div className="min0">
          <h2 className="t-section truncate" title={accountName(a)}>{accountName(a)}</h2>
          <p className="cell-sub truncate" title={a.id}>{a.display_name && a.email ? `${a.display_name} · ` : ""}{shortAccountId(a.id)}</p>
        </div>
        <IconButton icon="x" label="关闭" onClick={onClose} />
      </div>

      <div className="drawer-body">
        <section>
          <div className="row-between">
            <StateBadge state={a.state} />
            {plan && <span className="tag">{plan}</span>}
          </div>
          <p className="field-hint" style={{ marginTop: 6 }}>{STATE_HINT[a.state]}</p>
          {cooldown > 0 && (
            <p className="detail-line">
              冷却剩余 <strong className="mono">{fmtDuration(cooldown)}</strong>
              {a.cooldown_kind && <span className="t-muted">（{COOLDOWN_LABEL[a.cooldown_kind] ?? a.cooldown_kind}）</span>}
              {a.cooldown_until && <span className="t-muted"> · 至 {fmtFullDateTime(Date.parse(a.cooldown_until) / 1000)}</span>}
            </p>
          )}
          {a.auth_state && <p className="detail-line">授权状态：<strong>{a.auth_state === "suspended" ? "账号被封" : "令牌被撤销"}</strong>，需要重新登录，或在确认无误后手动启用。</p>}
          {a.last_error && <pre className="errbox">{a.last_error}</pre>}
        </section>

        <MetaEditor key={`${a.id}|${(a.tags ?? []).join(",")}|${a.note ?? ""}`} account={a} busy={busy}
          onSave={(tags, note) => run("meta", async () => { await api("/admin/accounts/meta", { body: { id: a.id, tags, note } }); }, "已保存标签和备注")} />

        <section>
          <h3 className="section-title">配额</h3>
          {q ? (
            <div className="quota-pair">
              <QuotaRow label="月度" used={q.monthly_used} limit={q.monthly_limit} foot={q.monthly_resets_at ? `重置 ${fmtFullDateTime(q.monthly_resets_at)}` : "本月已用"} />
              <QuotaRow label="会话" used={q.session_used} limit={q.session_limit} foot={q.session_resume_in_minutes ? `${q.session_resume_in_minutes} 分钟后恢复` : q.session_resets_at ? `重置 ${fmtClock(q.session_resets_at)}` : "当前窗口"} />
              {q.trial_expires_at ? (
                // .detail-line sets its own color, so the warning sits on a span.
                <p className="detail-line">
                  <span className={q.trial_expires_at - now / 1000 < 7 * 86400 ? "t-warn" : ""}>
                    免费试用 {fmtFullDateTime(q.trial_expires_at)} 到期
                    {q.trial_expires_at > now / 1000 ? `（剩 ${fmtDuration(Math.floor(q.trial_expires_at - now / 1000))}）` : "（已到期）"}
                    {q.monthly_resets_at && q.trial_expires_at < q.monthly_resets_at ? "，早于下次月度重置，届时不会恢复额度" : ""}
                  </span>
                </p>
              ) : null}
              <p className="field-hint">配额同步于 {fmtClock(q.updated_at)}</p>
            </div>
          ) : (
            <p className="field-hint">尚未拉取配额快照。</p>
          )}
          <Button size="sm" icon="refresh" loading={busy === "usage"} style={{ marginTop: 8 }} disabled={a.disabled}
            onClick={() => void run("usage", async () => { await api("/admin/accounts/bulk", { body: { action: "refresh-usage", ids: [a.id] } }); }, "已刷新配额")}>
            立即拉取配额
          </Button>
        </section>

        <section>
          <h3 className="section-title">连接</h3>
          <dl className="kv">
            <dt>区域</dt><dd className="mono">{a.region || "us-east-1"}</dd>
            <dt>租户</dt><dd className="mono">{a.tenant_host || "-"}</dd>
            <dt>出口代理</dt><dd className="mono">{a.proxy || "直连（未配置代理）"}</dd>
            <dt>Access Token</dt><dd>{a.access_expires_in_sec > 0 ? `${fmtDuration(a.access_expires_in_sec)}后过期` : "待自动刷新"}</dd>
            <dt>Refresh Token</dt><dd>{a.has_refresh_token ? (a.refresh_expires_in_sec ? `${fmtDuration(a.refresh_expires_in_sec)}后过期` : "有") : "没有"}</dd>
          </dl>
          {probe && (
            <p className={`detail-line ${probe.ok ? "" : "t-err"}`}>
              {probe.ok ? <>出口 IP <strong className="mono">{probe.ip}</strong> · {probe.latency}ms</> : <>探测失败：{probe.error}</>}
            </p>
          )}
        </section>

        <section>
          <h3 className="section-title">调度</h3>
          <dl className="kv">
            <dt>技能装载</dt>
            <dd title="最近的首轮里，Quick 没把客户端工具装上的比例；越高，分到的新对话越少，好转后自动恢复。">
              {a.preload ? `最近首轮 ${fmtNum(Math.round(a.preload.samples * 10) / 10)} 次 · 没装上 ${a.preload.miss_percent}%` : "暂无首轮记录"}
            </dd>
            <dt>统计以来</dt>
            <dd>{mine ? `${fmtNum(mine.requests)} 次 · ${fmtCompact(mine.total_tokens)} tok · 平均 ${fmtLatency(mine.avg_latency_ms)}${mine.errors ? ` · 失败 ${mine.errors}` : ""}` : "没有请求"}</dd>
          </dl>
        </section>

        <section>
          <h3 className="section-title">模型用量</h3>
          {!byModel.data ? (
            <p className="field-hint">{byModel.error || (byModel.loading ? "读取中…" : "还没有按模型的记录。")}</p>
          ) : (
            <div className="table-wrap">
              <table className="data subtable" aria-label="这个账号各模型的用量">
                <thead>
                  <tr><th>模型</th><th className="num">请求</th><th className="num" title="悬停看输入、输出和缓存读">Token</th><th className="num">成本</th><th className="num" title="从第一个字到回复结束的平均时间；悬停看首字延迟">平均输出</th><th className="num">输出合计</th></tr>
                </thead>
                <tbody>
                  {byModel.data.models.map((m) => (
                    <tr key={m.model}>
                      <td className="mono cell-main">{m.legacy ? <span className="t-muted" title="按模型记录上线前处理的请求，只有合计，没有模型、成本和耗时拆分。">升级前累计</span> : m.model}</td>
                      <td className="num mono">{fmtNum(m.requests)}</td>
                      <td className="num mono" title={`输入 ${fmtNum(m.input_tokens)} · 输出 ${fmtNum(m.output_tokens)} · 缓存读 ${fmtNum(m.cache_read_tokens)}`}>{fmtCompact(m.total_tokens)}</td>
                      <td className="num mono">{m.cost_usd > 0 ? "$" + m.cost_usd.toFixed(4) : "--"}</td>
                      <td className="num mono" title={`首字延迟 ${fmtLatency(m.avg_ttft_ms)}`}>{fmtLatency(m.avg_output_ms)}</td>
                      <td className="num mono">{fmtMs(m.output_ms)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {recon.data?.row && recon.data.row.monthly.windows > 0 && (
            <p className="field-hint" style={{ marginTop: 8 }}>
              月度配额对照：{fmtNum(recon.data.row.monthly.windows)} 个窗口用掉 {fmtNum(recon.data.row.monthly.units)} 单位，每单位约 {recon.data.row.monthly.output_sec_per_unit.toFixed(2)} 秒输出
              {recon.data.row.monthly.enough && recon.data.row.monthly.ratio_to_median ? `（对中位数 ×${recon.data.row.monthly.ratio_to_median.toFixed(2)}）` : `（窗口不足 ${recon.data.min} 个，暂不比较）`}
              {recon.data.row.monthly.outside_units > 0 ? `；另有 ${fmtNum(recon.data.row.monthly.outside_units)} 单位不是经本网关用掉的` : ""}。
            </p>
          )}
        </section>

        <section>
          <h3 className="section-title">跨对话数据</h3>
          <p className="detail-line">
            {a.isolation
              ? `已删除 Agent Files ${fmtNum(a.isolation.files_removed)} 个${a.isolation.files_failed ? ` · 删除失败 ${fmtNum(a.isolation.files_failed)} 个` : ""} · 留下空文件夹 ${fmtNum(a.isolation.empty_folders)} 个${a.isolation.memories_reset ? ` · 清空对话记忆 ${fmtNum(a.isolation.memories_reset)} 次` : ""}`
              : "还没检查"}
          </p>
          <p className="field-hint">
            模型的 Agent Files 跨对话保留，同账号的客户会互相读到：网关按 isolation_sweep_sec 定期删除，用过 Quick 自带工具的那一轮结束后也会检查。定期检查时若出现 Quick 从对话里提取的记忆，会重置该账号的全部记忆（只有账号自带的种子条目时不动）。
            {a.isolation ? ` 上次检查 ${fmtClock(a.isolation.checked_at)}。` : ""}
          </p>
        </section>

        <section>
          <h3 className="section-title">内置技能</h3>
          <p className="detail-line">
            {busy.startsWith("skills") ? "处理中，约需 1 分钟…" : cs ? (cs.enabled.length === 0 ? `已全部关闭 · 共 ${cs.total} 个` : `开启 ${cs.enabled.length} / ${cs.total}：${cs.enabled.join("、")}`) : "未检查"}
            {a.cloud_skills_manual && <span className="t-muted"> · 手动</span>}
          </p>
          <div className="btn-row">
            {(["check", "disable"] as const).map((act) => (
              <Button key={act} size="sm" disabled={!!busy} loading={busy === "skills:" + act}
                onClick={() => void run("skills:" + act, async () => { await api("/admin/accounts/cloud-skills", { body: { id: a.id, action: act } }); }, act === "check" ? "已检查" : "已全部关闭")}>
                {act === "check" ? "检查" : "全部关闭"}
              </Button>
            ))}
            {(a.cloud_skills_restorable ?? 0) > 0 && (
              <Button size="sm" disabled={!!busy} loading={busy === "skills:restore"} onClick={() => void run("skills:restore", async () => { await api("/admin/accounts/cloud-skills", { body: { id: a.id, action: "restore" } }); }, "已还原")}>
                还原 {a.cloud_skills_restorable}
              </Button>
            )}
          </div>
        </section>

        <section>
          <h3 className="section-title">设备记录</h3>
          <p className="detail-line">
            {busy === "outposts" ? "读取中，记录多时约需 1 分钟…" : op ? `共 ${fmtNum(op.total)} 条 · 可清理 ${fmtNum(op.removable)}${op.removed ? ` · 已清理 ${fmtNum(op.removed)}` : ""}` : "未读取"}
          </p>
          {working && busy !== "outposts" && <p className="field-hint">后台正在读取或清理设备记录，数字随进度更新；可以先关掉本页。</p>}
          {op && !busy && !working && <p className="field-hint">网关设备 {fmtNum(op.gateway)} · 空记录 {fmtNum(op.empty)} · 官方客户端 {fmtNum(op.official)} · 其他 {fmtNum(op.other)} · 在线 {fmtNum(op.online)}{op.dry_run ? " · 自动清理为 dry-run，只统计不删除" : ""}</p>}
          <div className="btn-row">
            <Button size="sm" disabled={!!busy || working} loading={busy === "outposts"} onClick={() => void run("outposts", async () => { await api("/admin/accounts/outposts", { body: { id: a.id } }); }, "已读取设备记录")}>{op ? "刷新" : "读取"}</Button>
            <Button size="sm" variant="danger-ghost" disabled={!!busy || working || op?.removable === 0} loading={busy === "outposts-clean"} onClick={() => void cleanNow()}>
              立即清理{op && op.removable > 0 ? `（${fmtNum(op.removable)} 条）` : ""}
            </Button>
          </div>
        </section>
      </div>

      <div className="drawer-foot">
        <Button size="sm" onClick={() => setProxyOpen(true)}>设置代理</Button>
        <Button size="sm" loading={busy === "probe"} onClick={() => void run("probe", async () => {
          try {
            const r = await api<{ egress_ip: string; latency_ms: number }>("/admin/accounts/probe-proxy", { body: { id: a.id } });
            setProbe({ ok: true, ip: r.egress_ip, latency: r.latency_ms });
          } catch (e) {
            setProbe({ ok: false, error: errMessage(e) });
          }
        })}>探测出口</Button>
        <Button size="sm" disabled={cooldown <= 0 && !a.last_error} onClick={() => void run("reset", async () => { await api("/admin/accounts/reset-cooldown", { body: { id: a.id } }); }, "已清除冷却")}>清除冷却</Button>
        <span className="grow" />
        <Button size="sm" variant="ghost" onClick={() => void run("toggle", async () => { await api("/admin/accounts/toggle", { body: { id: a.id, disabled: !a.disabled } }); }, a.disabled ? "已启用" : "已禁用")}>{a.disabled ? "启用" : "禁用"}</Button>
        <Button size="sm" variant="danger-ghost" onClick={async () => {
          if (!(await confirm({ title: "删除账号", body: <>将永久删除 <strong>{accountName(a)}</strong>，凭证文件一并移除，无法恢复。</>, confirmLabel: "删除", danger: true }))) return;
          await run("delete", async () => { await api("/admin/accounts/delete", { body: { id: a.id } }); }, "已删除");
          onClose();
        }}>删除</Button>
      </div>

      <ProxyDialog
        open={proxyOpen}
        title="设置出口代理"
        scope={accountName(a)}
        initial={globalProxy ? "" : a.proxy}
        onClose={() => setProxyOpen(false)}
        onSubmit={async (v: string) => {
          await api("/admin/accounts/proxy", { body: { id: a.id, proxy_url: v } });
          toast("出口代理已更新");
          detail.reload();
          onChanged();
        }}
      />
    </>
  );
}

/** Tags and note of an account; its key resets it when the saved values change. */
function MetaEditor({ account, busy, onSave }: { account: Account; busy: string; onSave: (tags: string[], note: string) => void }) {
  const saved = (account.tags ?? []).join(", ");
  const [tags, setTags] = useState(saved);
  const [note, setNote] = useState(account.note ?? "");
  const changed = tags.trim() !== saved || note.trim() !== (account.note ?? "");
  const parsed = tags.split(/[,，\n]/).map((t) => t.trim()).filter(Boolean);
  return (
    <section>
      <h3 className="section-title">标签与备注</h3>
      <label className="field-label" htmlFor="acct-tags">标签</label>
      <input id="acct-tags" className="input sm" name="tags" value={tags} maxLength={300}
        placeholder="用逗号分隔，如 12月批次, 供应商A" onChange={(e) => setTags(e.target.value)} />
      <label className="field-label" htmlFor="acct-note" style={{ marginTop: 8, display: "block" }}>备注</label>
      <textarea id="acct-note" className="textarea" name="note" rows={2} value={note} maxLength={500}
        placeholder="只有管理员能看到" onChange={(e) => setNote(e.target.value)} />
      <p className="field-hint">最多 8 个标签，每个 32 字以内；列表里点标签只看这一批，批量操作随筛选生效。不影响调度。</p>
      <div className="btn-row" style={{ marginTop: 6 }}>
        <Button size="sm" variant="primary" disabled={!changed || !!busy} loading={busy === "meta"} onClick={() => onSave(parsed, note.trim())}>保存</Button>
        {changed && <Button size="sm" variant="ghost" disabled={!!busy} onClick={() => { setTags(saved); setNote(account.note ?? ""); }}>撤销</Button>}
      </div>
    </section>
  );
}

function QuotaRow({ label, used, limit, foot }: { label: string; used: number; limit: number; foot: string }) {
  const p = pct(used, limit);
  return (
    <div className="quota-row">
      <div className="row-between">
        <span className="quota-label">{label}配额</span>
        <span className="mono">{fmtNum(used)}<span className="t-muted"> / {fmtNum(limit)}</span></span>
      </div>
      <Meter value={p} label={`${label}配额已用`} />
      <div className="row-between t-caption"><span className="mono">{p}%</span><span>{foot}</span></div>
    </div>
  );
}
