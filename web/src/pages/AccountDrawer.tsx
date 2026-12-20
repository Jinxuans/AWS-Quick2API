import { useEffect, useRef, useState } from "react";
import { api, errMessage } from "../api";
import { useApp, usePoll } from "../store";
import type { Account, AccountUseResponse, Metrics, ReconcileAccountRow, ReconcileResponse } from "../types";
import {
  COOLDOWN_LABEL, STATE_HINT, accountName, fmtClock, fmtCompact, fmtDuration, formatEdition, fmtFullDateTime, fmtLatency, fmtMs, fmtNum, fmtUnit, formatPlan, pct, shortAccountId,
} from "../format";
import { Drawer } from "../components/Modal";
import { Button, ErrorLine, IconButton, Meter, StateBadge, useNow } from "../components/ui";
import { ProxyDialog } from "./ProxyDialog";
import { t } from "../i18n";
import { rich } from "./rich";

type Probe = { ok: boolean; ip?: string; latency?: number; error?: string };

export function AccountDrawer({ id, onClose, onChanged }: { id: string; onClose: () => void; onChanged: () => void }) {
  return (
    <Drawer open={!!id} onClose={onClose} label={t("账号详情")}>
      {id && <Body id={id} onClose={onClose} onChanged={onChanged} />}
    </Drawer>
  );
}

function Body({ id, onClose, onChanged }: { id: string; onClose: () => void; onChanged: () => void }) {
  const { toast, confirm } = useApp();
  const detail = usePoll((signal) => api<{ account: Account }>("/admin/accounts/detail?id=" + encodeURIComponent(id), { signal }).then((r) => r.account), [id]);
  const usage = usePoll((signal) => api<Metrics>("/admin/metrics", { signal }), []);
  const byModel = usePoll((signal) => api<AccountUseResponse>("/admin/usage/accounts?limit=1&account_id=" + encodeURIComponent(id), { signal }).then((r) => r.accounts[0] ?? null), [id]);
  const recon = usePoll((signal) => api<ReconcileResponse>("/admin/usage/reconcile?limit=1&account_id=" + encodeURIComponent(id), { signal }).then((r) => ({ min: r.min_windows, hours: r.model.session.window_hours, row: r.accounts[0] ?? null })), [id]);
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
    toast(t("设备记录清理结束，已清理 {n} 条", { n: fmtNum(removedNow - cleanFrom.current) }));
    cleanFrom.current = null;
    cleanSeen.current = false;
  }, [working, removedNow, toast]);

  if (!a) {
    return (
      <>
        <div className="drawer-head">
          <h2 className="t-section">{t("账号详情")}</h2>
          <IconButton icon="x" label={t("关闭")} onClick={onClose} />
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
  const plan = formatPlan(q) || formatEdition(a.edition);
  const cs = a.cloud_skills;
  const op = a.outposts;
  const globalProxy = !!a.proxy?.endsWith("(global)");

  const cleanNow = async () => {
    const ok = await confirm({
      title: t("清理设备记录"),
      body: (
        <>
          <p>{op ? t("上次读取时有 {n} 条可清理。", { n: fmtNum(op.removable) }) : t("还没读取过，会先读取再清理。")}</p>
          <p>{t("会删除这个账号里离线超过 1 小时的网关设备和空记录；官方客户端、在线设备、其他名字的记录和本网关仍在用的会话不会动。每条约 2 秒，在后台进行，关掉本页也会继续。")}</p>
        </>
      ),
      confirmLabel: t("开始清理"),
      danger: true,
    });
    if (!ok) return;
    cleanFrom.current = op?.removed ?? 0;
    await run("outposts-clean", async () => {
      await api("/admin/accounts/outposts/clean", { body: { id: a.id } });
      cleanSeen.current = true;
    }, t("已开始清理，在后台进行"));
  };

  return (
    <>
      <div className="drawer-head">
        <div className="min0">
          <h2 className="t-section truncate" title={accountName(a)}>{accountName(a)}</h2>
          <p className="cell-sub truncate" title={a.id}>{a.display_name && a.email ? `${a.display_name} · ` : ""}{shortAccountId(a.id)}</p>
        </div>
        <IconButton icon="x" label={t("关闭")} onClick={onClose} />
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
              {rich(t("冷却剩余 {b}"), { b: <strong className="mono">{fmtDuration(cooldown)}</strong> })}
              {a.cooldown_kind && <span className="t-muted"> {t("（{label}）", { label: COOLDOWN_LABEL[a.cooldown_kind] ?? a.cooldown_kind })}</span>}
              {a.cooldown_until && <span className="t-muted"> · {t("至 {date}", { date: fmtFullDateTime(Date.parse(a.cooldown_until) / 1000) })}</span>}
            </p>
          )}
          {a.auth_state && <p className="detail-line">{rich(t("授权状态：{b}，需要重新登录，或在确认无误后手动启用。"), { b: <strong>{a.auth_state === "suspended" ? t("账号被封") : t("令牌被撤销")}</strong> })}</p>}
          {a.last_error && <pre className="errbox">{a.last_error}</pre>}
        </section>

        <MetaEditor key={`${a.id}|${(a.tags ?? []).join(",")}|${a.note ?? ""}`} account={a} busy={busy}
          onSave={(tags, note) => run("meta", async () => { await api("/admin/accounts/meta", { body: { id: a.id, tags, note } }); }, t("已保存标签和备注"))} />

        <section>
          <h3 className="section-title">{t("配额")}</h3>
          {q ? (
            <div className="quota-pair">
              {(q.monthly_limit > 0 || q.monthly_soft || q.monthly_used > 0) ? (
                <QuotaRow label={t("月度配额")} used={q.monthly_used} limit={q.monthly_limit} foot={q.monthly_resets_at ? t("重置 {time}", { time: fmtFullDateTime(q.monthly_resets_at) }) : t("本月已用")} />
              ) : (
                <p className="field-hint">{t("服务端未返回月度配额。")}</p>
              )}
              {q.monthly_soft && (
                <p className="field-hint">
                  {q.monthly_limit > 0
                    ? t("企业账号超出月度额度后仍可继续使用（超额按量计费）。")
                    : t("该账号没有月度上限，仅显示已用量。")}
                </p>
              )}
              {((q.overage_limit ?? 0) > 0 || (q.overage_used ?? 0) > 0) ? (
                <QuotaRow label={t("月度超额")} used={q.overage_used ?? 0} limit={q.overage_limit ?? 0} foot={q.overage_resets_at ? t("重置 {time}", { time: fmtFullDateTime(q.overage_resets_at) }) : t("本月已用")} />
              ) : null}
              <QuotaRow label={t("会话配额")} used={q.session_used} limit={q.session_limit} foot={q.session_resume_in_minutes ? t("{n} 分钟后恢复", { n: q.session_resume_in_minutes }) : q.session_resets_at ? t("重置 {time}", { time: fmtClock(q.session_resets_at) }) : t("当前窗口")} />
              {q.trial_expires_at ? (
                // .detail-line sets its own color, so the warning sits on a span.
                <p className="detail-line">
                  <span className={q.trial_expires_at - now / 1000 < 7 * 86400 ? "t-warn" : ""}>
                    {trialText(q.trial_expires_at, q.monthly_resets_at, now / 1000)}
                  </span>
                </p>
              ) : null}
              <p className="field-hint">{t("配额同步于 {time}", { time: fmtClock(q.updated_at) })}</p>
            </div>
          ) : (
            <p className="field-hint">{t("尚未拉取配额快照。")}</p>
          )}
          <Button size="sm" icon="refresh" loading={busy === "usage"} style={{ marginTop: 8 }} disabled={a.disabled}
            onClick={() => void run("usage", async () => { await api("/admin/accounts/bulk", { body: { action: "refresh-usage", ids: [a.id] } }); }, t("已刷新配额"))}>
            {t("立即拉取配额")}
          </Button>
        </section>

        <section>
          <h3 className="section-title">{t("连接")}</h3>
          <dl className="kv">
            <dt>{t("区域")}</dt><dd className="mono">{a.region || "us-east-1"}</dd>
            <dt>{t("类型")}</dt><dd>{a.provider === "gateway" ? t("企业 SSO") : t("个人账号")}</dd>
            <dt>{t("套餐")}</dt><dd>{plan || "-"}</dd>
            <dt>{t("独占绑定")}</dt><dd>{a.bound_key ? <span className="mono">#{a.bound_key.id}{a.bound_key.name ? ` · ${a.bound_key.name}` : ""}</span> : "-"}</dd>
            <dt>{t("租户")}</dt><dd className="mono">{a.tenant_host || "-"}</dd>
            <dt>{t("出口代理")}</dt><dd className="mono">{a.proxy || t("直连（未配置代理）")}</dd>
            <dt>Access Token</dt><dd>{a.access_expires_in_sec > 0 ? t("{duration}后过期", { duration: fmtDuration(a.access_expires_in_sec) }) : t("待自动刷新")}</dd>
            <dt>Refresh Token</dt><dd>{a.has_refresh_token ? (a.refresh_expires_in_sec ? t("{duration}后过期", { duration: fmtDuration(a.refresh_expires_in_sec) }) : t("有")) : t("没有")}</dd>
          </dl>
          {probe && (
            <p className={`detail-line ${probe.ok ? "" : "t-err"}`}>
              {probe.ok ? rich(t("出口 IP {b} · {latency}ms", { latency: probe.latency ?? "" }), { b: <strong className="mono">{probe.ip}</strong> }) : t("探测失败：{error}", { error: probe.error ?? "" })}
            </p>
          )}
        </section>

        <section>
          <h3 className="section-title">{t("调度")}</h3>
          <dl className="kv">
            <dt>{t("技能装载")}</dt>
            <dd title={t("最近的首轮里，Quick 没把客户端工具装上的比例；越高，分到的新对话越少，好转后自动恢复。")}>
              {a.preload ? t("最近首轮 {n} 次 · 没装上 {percent}%", { n: fmtNum(Math.round(a.preload.samples * 10) / 10), percent: a.preload.miss_percent }) : t("暂无首轮记录")}
            </dd>
            <dt>{t("统计以来")}</dt>
            <dd>{mine ? usageText(mine) : t("没有请求")}</dd>
          </dl>
        </section>

        <section>
          <h3 className="section-title">{t("模型用量")}</h3>
          {!byModel.data ? (
            <p className="field-hint">{byModel.error || (byModel.loading ? t("读取中…") : t("还没有按模型的记录。"))}</p>
          ) : (
            <div className="table-wrap">
              <table className="data subtable" aria-label={t("这个账号各模型的用量")}>
                <thead>
                  <tr><th>{t("模型")}</th><th className="num">{t("请求")}</th><th className="num" title={t("悬停看输入、输出和缓存读")}>Token</th><th className="num">{t("成本")}</th><th className="num" title={t("从第一个字到回复结束的平均时间；悬停看首字延迟")}>{t("平均输出")}</th><th className="num">{t("输出合计")}</th></tr>
                </thead>
                <tbody>
                  {byModel.data.models.map((m) => (
                    <tr key={m.model}>
                      <td className="mono cell-main">{m.legacy ? <span className="t-muted" title={t("按模型记录上线前处理的请求，只有合计，没有模型、成本和耗时拆分。")}>{t("升级前累计")}</span> : m.model}</td>
                      <td className="num mono">{fmtNum(m.requests)}</td>
                      <td className="num mono" title={t("输入 {input} · 输出 {output} · 缓存读 {cache}", { input: fmtNum(m.input_tokens), output: fmtNum(m.output_tokens), cache: fmtNum(m.cache_read_tokens) })}>{fmtCompact(m.total_tokens)}</td>
                      <td className="num mono">{m.cost_usd > 0 ? "$" + m.cost_usd.toFixed(4) : "--"}</td>
                      <td className="num mono" title={t("首字延迟 {latency}", { latency: fmtLatency(m.avg_ttft_ms) })}>{fmtLatency(m.avg_output_ms)}</td>
                      <td className="num mono">{fmtMs(m.output_ms)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {recon.data?.row && reconText(recon.data.row, recon.data.min, recon.data.hours).map((line) => (
            <p key={line} className="field-hint" style={{ marginTop: 8 }}>{line}</p>
          ))}
        </section>

        <section>
          <h3 className="section-title">{t("跨对话数据")}</h3>
          <p className="detail-line">
            {a.isolation ? isolationText(a.isolation) : t("还没检查")}
          </p>
          <p className="field-hint">
            {t("模型的 Agent Files 跨对话保留，同账号的客户会互相读到：网关每 30 分钟删除一次，用过 Quick 自带工具的那一轮结束后也会检查。定期检查时若出现 Quick 从对话里提取的记忆，会重置该账号的全部记忆（只有账号自带的种子条目时不动）。")}
            {a.isolation ? " " + t("上次检查 {time}。", { time: fmtClock(a.isolation.checked_at) }) : ""}
          </p>
        </section>

        <section>
          <h3 className="section-title">{t("内置技能")}</h3>
          <p className="detail-line">
            {busy.startsWith("skills") ? t("处理中，约需 1 分钟…") : cs ? (cs.enabled.length === 0 ? t("已全部关闭 · 共 {total} 个", { total: cs.total }) : t("开启 {on} / {total}：{list}", { on: cs.enabled.length, total: cs.total, list: cs.enabled.join(t("、")) })) : t("未检查")}
            {a.cloud_skills_manual && <span className="t-muted"> · {t("手动")}</span>}
          </p>
          <div className="btn-row">
            {(["check", "disable"] as const).map((act) => (
              <Button key={act} size="sm" disabled={!!busy} loading={busy === "skills:" + act}
                onClick={() => void run("skills:" + act, async () => { await api("/admin/accounts/cloud-skills", { body: { id: a.id, action: act } }); }, act === "check" ? t("已检查") : t("已全部关闭"))}>
                {act === "check" ? t("检查") : t("全部关闭")}
              </Button>
            ))}
            {(a.cloud_skills_restorable ?? 0) > 0 && (
              <Button size="sm" disabled={!!busy} loading={busy === "skills:restore"} onClick={() => void run("skills:restore", async () => { await api("/admin/accounts/cloud-skills", { body: { id: a.id, action: "restore" } }); }, t("已还原"))}>
                {t("还原 {n}", { n: a.cloud_skills_restorable ?? 0 })}
              </Button>
            )}
          </div>
        </section>

        <section>
          <h3 className="section-title">{t("设备记录")}</h3>
          <p className="detail-line">
            {busy === "outposts" ? t("读取中，记录多时约需 1 分钟…") : op ? (op.removed ? t("共 {total} 条 · 可清理 {removable} · 已清理 {removed}", { total: fmtNum(op.total), removable: fmtNum(op.removable), removed: fmtNum(op.removed) }) : t("共 {total} 条 · 可清理 {removable}", { total: fmtNum(op.total), removable: fmtNum(op.removable) })) : t("未读取")}
          </p>
          {working && busy !== "outposts" && <p className="field-hint">{t("后台正在读取或清理设备记录，数字随进度更新；可以先关掉本页。")}</p>}
          {op && !busy && !working && <p className="field-hint">{t("网关设备 {gateway} · 空记录 {empty} · 官方客户端 {official} · 其他 {other} · 在线 {online}", { gateway: fmtNum(op.gateway), empty: fmtNum(op.empty), official: fmtNum(op.official), other: fmtNum(op.other), online: fmtNum(op.online) })}</p>}
          <div className="btn-row">
            <Button size="sm" disabled={!!busy || working} loading={busy === "outposts"} onClick={() => void run("outposts", async () => { await api("/admin/accounts/outposts", { body: { id: a.id } }); }, t("已读取设备记录"))}>{op ? t("刷新") : t("读取")}</Button>
            <Button size="sm" variant="danger-ghost" disabled={!!busy || working || op?.removable === 0} loading={busy === "outposts-clean"} onClick={() => void cleanNow()}>
              {op && op.removable > 0 ? t("立即清理（{n} 条）", { n: fmtNum(op.removable) }) : t("立即清理")}
            </Button>
          </div>
        </section>
      </div>

      <div className="drawer-foot">
        <Button size="sm" onClick={() => setProxyOpen(true)}>{t("设置代理")}</Button>
        <Button size="sm" loading={busy === "probe"} onClick={() => void run("probe", async () => {
          try {
            const r = await api<{ egress_ip: string; latency_ms: number }>("/admin/accounts/probe-proxy", { body: { id: a.id } });
            setProbe({ ok: true, ip: r.egress_ip, latency: r.latency_ms });
          } catch (e) {
            setProbe({ ok: false, error: errMessage(e) });
          }
        })}>{t("探测出口")}</Button>
        <Button size="sm" disabled={cooldown <= 0 && !a.last_error} onClick={() => void run("reset", async () => { await api("/admin/accounts/reset-cooldown", { body: { id: a.id } }); }, t("已清除冷却"))}>{t("清除冷却")}</Button>
        <span className="grow" />
        <Button size="sm" variant="ghost" onClick={() => void run("toggle", async () => { await api("/admin/accounts/toggle", { body: { id: a.id, disabled: !a.disabled } }); }, a.disabled ? t("已启用") : t("已禁用"))}>{a.disabled ? t("启用") : t("禁用")}</Button>
        <Button size="sm" variant="danger-ghost" onClick={async () => {
          if (!(await confirm({ title: t("删除账号"), body: <>{rich(t("将永久删除 {b}，凭证文件一并移除，无法恢复。"), { b: <strong>{accountName(a)}</strong> })}</>, confirmLabel: t("删除"), danger: true }))) return;
          await run("delete", async () => { await api("/admin/accounts/delete", { body: { id: a.id } }); }, t("已删除"));
          onClose();
        }}>{t("删除")}</Button>
      </div>

      <ProxyDialog
        open={proxyOpen}
        title={t("设置出口代理")}
        scope={accountName(a)}
        initial={globalProxy ? "" : a.proxy}
        onClose={() => setProxyOpen(false)}
        onSubmit={async (v: string) => {
          await api("/admin/accounts/proxy", { body: { id: a.id, proxy_url: v } });
          toast(t("出口代理已更新"));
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
  const parsed = tags.split(/[,\uff0c\n]/).map((tag) => tag.trim()).filter(Boolean);
  return (
    <section>
      <h3 className="section-title">{t("标签与备注")}</h3>
      <label className="field-label" htmlFor="acct-tags">{t("标签")}</label>
      <input id="acct-tags" className="input sm" name="tags" value={tags} maxLength={300}
        placeholder={t("用逗号分隔，如 12月批次, 供应商A")} onChange={(e) => setTags(e.target.value)} />
      <label className="field-label" htmlFor="acct-note" style={{ marginTop: 8, display: "block" }}>{t("备注")}</label>
      <textarea id="acct-note" className="textarea" name="note" rows={2} value={note} maxLength={500}
        placeholder={t("只有管理员能看到")} onChange={(e) => setNote(e.target.value)} />
      <p className="field-hint">{t("最多 8 个标签，每个 32 字以内；列表里点标签只看这一批，批量操作随筛选生效。不影响调度。")}</p>
      <div className="btn-row" style={{ marginTop: 6 }}>
        <Button size="sm" variant="primary" disabled={!changed || !!busy} loading={busy === "meta"} onClick={() => onSave(parsed, note.trim())}>{t("保存")}</Button>
        {changed && <Button size="sm" variant="ghost" disabled={!!busy} onClick={() => { setTags(saved); setNote(account.note ?? ""); }}>{t("撤销")}</Button>}
      </div>
    </section>
  );
}

function QuotaRow({ label, used, limit, foot }: { label: string; used: number; limit: number; foot: string }) {
  if (limit <= 0) {
    return (
      <div className="quota-row">
        <div className="row-between">
          <span className="quota-label">{label}</span>
          <span className="mono">{fmtNum(used)}<span className="t-muted"> · {t("无上限")}</span></span>
        </div>
        <div className="row-between t-caption"><span>{t("无上限")}</span><span>{foot}</span></div>
      </div>
    );
  }
  const p = pct(used, limit);
  return (
    <div className="quota-row">
      <div className="row-between">
        <span className="quota-label">{label}</span>
        <span className="mono">{fmtNum(used)}<span className="t-muted"> / {fmtNum(limit)}</span></span>
      </div>
      <Meter value={p} label={t("{label}已用", { label })} />
      <div className="row-between t-caption"><span className="mono">{p}%</span><span>{foot}</span></div>
    </div>
  );
}

/** The free-trial line: when it ends, how long is left, and whether the monthly reset comes after it. */
function trialText(expiresAt: number, monthlyResetsAt: number | undefined, nowSec: number): string {
  const date = fmtFullDateTime(expiresAt);
  const before = !!monthlyResetsAt && expiresAt < monthlyResetsAt;
  if (expiresAt > nowSec) {
    const duration = fmtDuration(Math.floor(expiresAt - nowSec));
    return before
      ? t("免费试用 {date} 到期（剩 {duration}），早于下次月度重置，届时不会恢复额度", { date, duration })
      : t("免费试用 {date} 到期（剩 {duration}）", { date, duration });
  }
  return before
    ? t("免费试用 {date} 到期（已到期），早于下次月度重置，届时不会恢复额度", { date })
    : t("免费试用 {date} 到期（已到期）", { date });
}

type UseTotals = Metrics["by_account"][number];

/** Requests, tokens and latency of the account since the statistics began. */
function usageText(m: UseTotals): string {
  const vars = { requests: fmtNum(m.requests), tokens: fmtCompact(m.total_tokens), latency: fmtLatency(m.avg_latency_ms), errors: m.errors };
  return m.errors ? t("{requests} 次 · {tokens} tok · 平均 {latency} · 失败 {errors}", vars) : t("{requests} 次 · {tokens} tok · 平均 {latency}", vars);
}

type Isolation = NonNullable<Account["isolation"]>;

/** What the last cross-conversation sweep removed and left behind, one short phrase per fact. */
function isolationText(i: Isolation): string {
  const parts = [t("已删除 Agent Files {n} 个", { n: fmtNum(i.files_removed) })];
  if (i.files_failed) parts.push(t("删除失败 {n} 个", { n: fmtNum(i.files_failed) }));
  parts.push(t("留下空文件夹 {n} 个", { n: fmtNum(i.empty_folders) }));
  if (i.memories_reset) parts.push(t("清空对话记忆 {n} 次", { n: fmtNum(i.memories_reset) }));
  return parts.join(" · ");
}

/** Monthly units against the fitted formula once the account has windows, and the session reading when 5 h of history cover it. */
function reconText(row: ReconcileAccountRow, minWindows: number, hours: number): string[] {
  const lines: string[] = [];
  const m = row.monthly;
  if (m.windows > 0) {
    const vars = { windows: fmtNum(m.windows), units: fmtUnit(m.units), predicted: fmtUnit(m.predicted_units), ratio: m.ratio.toFixed(2), min: minWindows };
    const parts = [
      m.enough
        ? t("月度配额对照：{windows} 个窗口用掉 {units} 单位，按公式预测 {predicted} 单位（实际 / 预测 ×{ratio}）。", vars)
        : t("月度配额对照：{windows} 个窗口用掉 {units} 单位，按公式预测 {predicted} 单位（窗口不足 {min} 个，暂不比较）。", vars),
    ];
    if (m.late_units > 0) parts.push(t("其中 {late} 单位是 Quick 晚几分钟才记上的。", { late: fmtUnit(m.late_units) }));
    if (m.outside_units > 0) parts.push(t("另有 {outside} 单位不是经本网关用掉的。", { outside: fmtUnit(m.outside_units) }));
    lines.push(parts.join(" "));
  }
  const s = row.session;
  if (s.covered && s.samples > 0) {
    lines.push(t("会话配额对照：{samples} 个读数，已用 {used}%，按滚动 {hours} 小时预测 {predicted}%（实际 / 预测 ×{ratio}）。", {
      samples: fmtNum(s.samples), used: fmtUnit(s.used_percent), predicted: fmtUnit(s.predicted_percent), ratio: s.ratio.toFixed(2), hours,
    }));
  }
  return lines;
}
