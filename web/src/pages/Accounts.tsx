import { useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { api, errMessage } from "../api";
import { useApp, usePoll } from "../store";
import type { Account, AccountList, AccountState, BulkResult, PoolSummary, QuotaInfo } from "../types";
import { STATE_LABEL, STATE_ORDER, accountName, fmtFullDateTime, fmtNum, fmtShortDuration, formatEdition, formatPlanName, pct } from "../format";
import { Alerts } from "../components/Alerts";
import { Icon } from "../components/Icon";
import { PoolBar } from "../components/PoolBar";
import { Button, Checkbox, Empty, ErrorLine, IconButton, Menu, Meter, SearchInput, StateBadge, useDebounced, useMediaQuery, useNow } from "../components/ui";
import { AccountDrawer } from "./AccountDrawer";
import { AddAccountDialog } from "./AddAccountDialog";
import { ProxyDialog } from "./ProxyDialog";
import { t } from "../i18n";
import { rich } from "./rich";

const SORTS: { value: string; label: string }[] = [
  { value: "state", label: t("按状态排序") },
  { value: "email", label: t("按账号排序") },
  { value: "monthly_percent", label: t("按月配额用量排序") },
  { value: "session_percent", label: t("按会话配额用量排序") },
  { value: "cooldown", label: t("按冷却剩余排序") },
  { value: "access_expires", label: t("按 Token 剩余排序") },
  { value: "preload_miss", label: t("按技能装载落空排序") },
];
const SIZES = [20, 25, 50, 100, 200];

/** Secondary columns: hidden until asked for (the drawer shows them all). */
const OPTIONAL_COLS = [
  { key: "proxy", label: t("出口代理") },
  { key: "token", label: t("Token 剩余") },
  { key: "preload", label: t("技能装载") },
] as const;
type ColKey = (typeof OPTIONAL_COLS)[number]["key"];
const COLS_KEY = "quick2api.accounts.columns";

function loadCols(): Record<ColKey, boolean> {
  const cols = { proxy: false, token: false, preload: false };
  try {
    const saved = JSON.parse(localStorage.getItem(COLS_KEY) ?? "{}") as Partial<Record<ColKey, unknown>>;
    for (const c of OPTIONAL_COLS) cols[c.key] = saved[c.key] === true;
  } catch { /* unreadable or unavailable storage: keep the defaults */ }
  return cols;
}

interface Query {
  q: string;
  state: AccountState[];
  region: string;
  tag: string;
  sort: string;
  order: "asc" | "desc";
  page: number;
  size: number;
}

function readQuery(p: URLSearchParams, defaultSize: number): Query {
  const valid = new Set<string>(STATE_ORDER);
  return {
    q: p.get("q") ?? "",
    state: (p.get("state") ?? "").split(",").filter((s): s is AccountState => valid.has(s)),
    region: p.get("region") ?? "",
    tag: p.get("tag") ?? "",
    sort: SORTS.some((s) => s.value === p.get("sort")) ? p.get("sort")! : "state",
    order: p.get("order") === "desc" ? "desc" : "asc",
    page: Math.max(1, Number(p.get("page")) || 1),
    size: SIZES.includes(Number(p.get("size"))) ? Number(p.get("size")) : defaultSize,
  };
}

function filterParams(q: Query): URLSearchParams {
  const p = new URLSearchParams();
  if (q.q) p.set("q", q.q);
  if (q.state.length) p.set("state", q.state.join(","));
  if (q.region) p.set("region", q.region);
  if (q.tag) p.set("tag", q.tag);
  return p;
}

/** "5 个账号", with its own wording for exactly one. */
function accountsText(n: number): string {
  return n === 1 ? t("1 个账号") : t("{n} 个账号", { n: fmtNum(n) });
}

type Target = { ids: string[] } | { filter: { q: string; state: string; region: string; tag: string } };

export function Accounts() {
  const app = useApp();
  const { toast, confirm, reloadSummary } = app;
  const [params, setParams] = useSearchParams();
  const mobile = useMediaQuery("(max-width: 640px)");
  const query = useMemo(() => readQuery(params, mobile ? 20 : 50), [params, mobile]);
  const [cols, setCols] = useState(loadCols);
  const toggleCol = (k: ColKey) =>
    setCols((prev) => {
      const next = { ...prev, [k]: !prev[k] };
      try { localStorage.setItem(COLS_KEY, JSON.stringify(next)); } catch { /* storage unavailable: the choice lasts this visit */ }
      return next;
    });
  const openId = params.get("acct") ?? "";

  const patchParams = (patch: Record<string, string | null>, resetPage = true) =>
    setParams((prev) => {
      const n = new URLSearchParams(prev);
      for (const [k, v] of Object.entries(patch)) {
        if (v === null || v === "") n.delete(k);
        else n.set(k, v);
      }
      if (resetPage && !("page" in patch)) n.delete("page");
      return n;
    }, { replace: true });

  const setStates = (s: AccountState[]) => patchParams({ state: s.join(",") });
  const toggleState = (s: AccountState) => setStates(query.state.includes(s) ? query.state.filter((x) => x !== s) : [...query.state, s]);

  /* search box: local text, debounced into the URL */
  const [text, setText] = useState(query.q);
  const debounced = useDebounced(text, 250);
  useEffect(() => { if (debounced !== query.q) patchParams({ q: debounced }); /* eslint-disable-next-line react-hooks/exhaustive-deps */ }, [debounced]);
  useEffect(() => { if (query.q !== text && query.q !== debounced) setText(query.q); /* eslint-disable-next-line react-hooks/exhaustive-deps */ }, [query.q]);

  /* list */
  const qs = useMemo(() => {
    const p = filterParams(query);
    p.set("sort", query.sort);
    p.set("order", query.order);
    p.set("page", String(query.page));
    p.set("page_size", String(query.size));
    return p.toString();
  }, [query]);
  const list = usePoll((signal) => api<AccountList>("/admin/accounts?" + qs, { signal }), [qs]);
  const data = list.data;
  const rows = data?.items ?? [];
  const summary: PoolSummary | undefined = data?.summary ?? app.summary ?? undefined;

  const fetchedAt = useRef(Date.now());
  useEffect(() => { fetchedAt.current = Date.now(); }, [data]);
  const now = useNow(1000);
  const elapsed = Math.floor((now - fetchedAt.current) / 1000);

  /* selection */
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [allMatching, setAllMatching] = useState(false);
  const filterKey = filterParams(query).toString();
  useEffect(() => { setSelected(new Set()); setAllMatching(false); }, [filterKey]);

  const pageIds = rows.map((r) => r.id);
  const pageAll = pageIds.length > 0 && pageIds.every((id) => selected.has(id));
  const pageSome = pageIds.some((id) => selected.has(id));
  const matched = data?.matched ?? 0;
  const count = allMatching ? matched : selected.size;
  const togglePage = () =>
    setSelected((prev) => {
      const n = new Set(prev);
      if (pageAll) pageIds.forEach((id) => n.delete(id));
      else pageIds.forEach((id) => n.add(id));
      return n;
    });
  const clearSelection = () => { setSelected(new Set()); setAllMatching(false); };

  /* dialogs */
  const [adding, setAdding] = useState(false);
  const [bulkProxy, setBulkProxy] = useState(false);
  const [busy, setBusy] = useState("");
  const [progress, setProgress] = useState("");

  const refreshAll = () => { list.reload(); reloadSummary(); };
  const filterDesc = () => {
    const parts: string[] = [];
    if (query.state.length) parts.push(query.state.map((s) => STATE_LABEL[s]).join(t("、")));
    if (query.region) parts.push(query.region);
    if (query.tag) parts.push(t("标签“{tag}”", { tag: query.tag }));
    if (query.q) parts.push(t("含“{q}”", { q: query.q }));
    return parts.length ? t("当前筛选：{parts}", { parts: parts.join(" · ") }) : t("当前没有筛选，即全部账号");
  };

  /** Every id matching the current filter, read 500 at a time. */
  const allMatchingIds = async (): Promise<string[]> => {
    const ids: string[] = [];
    for (let page = 1; ; page++) {
      const p = filterParams(query);
      p.set("sort", "email");
      p.set("page", String(page));
      p.set("page_size", "500");
      const res = await api<AccountList>("/admin/accounts?" + p.toString());
      ids.push(...res.items.map((i) => i.id));
      if (page >= res.pages) return ids;
    }
  };

  const resolveTarget = async (action: string): Promise<Target> => {
    if (!allMatching) return { ids: [...selected] };
    const f = { q: query.q, state: query.state.join(","), region: query.region, tag: query.tag };
    if (action === "refresh-usage" || (action === "delete" && !f.q && !f.state && !f.region && !f.tag)) return { ids: await allMatchingIds() };
    return { filter: f };
  };

  const bulk = async (action: string, verb: string, extra: Record<string, unknown> = {}) => {
    setBusy(action);
    try {
      const target = await resolveTarget(action);
      let total: BulkResult = { status: "ok", action, requested: 0, succeeded: 0, changed: 0, skipped: 0, failed: [] };
      const calls: Target[] = [];
      if (action === "refresh-usage" && "ids" in target) {
        for (let i = 0; i < target.ids.length; i += 100) calls.push({ ids: target.ids.slice(i, i + 100) });
      } else {
        calls.push(target);
      }
      let done = 0;
      for (const call of calls) {
        if (action === "refresh-usage") setProgress(`${verb} ${done}/${"ids" in target ? target.ids.length : "?"}`);
        const r = await api<BulkResult>("/admin/accounts/bulk", { body: { action, ...call, ...extra } });
        total = {
          ...total,
          requested: total.requested + r.requested,
          succeeded: total.succeeded + r.succeeded,
          changed: total.changed + r.changed,
          skipped: total.skipped + r.skipped,
          failed: [...total.failed, ...r.failed].slice(0, 50),
        };
        done += "ids" in call ? call.ids.length : 0;
      }
      const failedN = total.failed.length;
      if (action === "clean-outposts") {
        const vars = { accounts: accountsText(total.succeeded), skipped: fmtNum(total.skipped) };
        const message = total.succeeded
          ? total.skipped
            ? t("已开始清理 {accounts} 的设备记录，在后台进行；跳过 {skipped} 个（正在清理、已禁用或需重新登录）", vars)
            : t("已开始清理 {accounts} 的设备记录，在后台进行", vars)
          : total.skipped
            ? t("没有可清理的账号；跳过 {skipped} 个（正在清理、已禁用或需重新登录）", vars)
            : t("没有可清理的账号");
        toast(message, total.succeeded ? "ok" : "err");
      } else {
        const parts = [t("成功 {n}", { n: fmtNum(total.succeeded) })];
        if (total.changed !== total.succeeded) parts.push(t("实际变更 {n}", { n: fmtNum(total.changed) }));
        if (total.skipped) parts.push(t("跳过 {n}", { n: fmtNum(total.skipped) }));
        if (failedN) parts.push(t("失败 {n}", { n: fmtNum(failedN) }));
        const detail = parts.join(t("，"));
        toast(failedN ? t("{verb}：{detail}（{error}）", { verb, detail, error: total.failed[0].error }) : t("{verb}：{detail}", { verb, detail }), failedN ? "err" : "ok");
      }
      clearSelection();
      refreshAll();
    } catch (e) {
      toast(t("{verb}失败：{error}", { verb, error: errMessage(e) }), "err");
    } finally {
      setBusy("");
      setProgress("");
    }
  };

  const scopeText = () => (allMatching ? t("全部 {n} 个匹配账号（{filter}）", { n: fmtNum(matched), filter: filterDesc() }) : selected.size === 1 ? t("所选 1 个账号") : t("所选 {n} 个账号", { n: fmtNum(selected.size) }));

  const askBulk = async (action: string, verb: string, title: string, danger = false) => {
    const ok = await confirm({
      title,
      body: <><p>{rich(t("{verb} {b}。", { verb }), { b: <strong>{scopeText()}</strong> })}</p>{danger && <p>{t("此操作无法撤销。")}</p>}</>,
      confirmLabel: verb,
      danger,
    });
    if (ok) await bulk(action, verb);
  };

  const cleanOutposts = async () => {
    const ok = await confirm({
      title: t("清理设备记录"),
      body: (
        <>
          <p>{rich(t("清理 {b} 里已确认无用的设备记录。"), { b: <strong>{scopeText()}</strong> })}</p>
          <p>{t("只删离线超过 1 小时的网关设备和空记录；官方客户端、在线设备、其他名字的记录和本网关仍在用的会话不会动。已禁用、需重新登录和正在清理的账号会跳过。")}</p>
          <p>{t("同时清理 4 个账号，单个账号每条约 2 秒；在后台进行，关掉页面也会继续。")}</p>
        </>
      ),
      confirmLabel: t("开始清理"),
      danger: true,
    });
    if (ok) await bulk("clean-outposts", t("清理设备记录"));
  };

  /* single-row actions */
  const rowAction = async (a: Account, kind: "probe" | "reset" | "toggle" | "delete") => {
    try {
      if (kind === "probe") {
        const r = await api<{ egress_ip: string; latency_ms: number }>("/admin/accounts/probe-proxy", { body: { id: a.id } });
        toast(t("{name} 出口 {ip} · {ms}ms", { name: accountName(a), ip: r.egress_ip, ms: r.latency_ms }));
        return;
      }
      if (kind === "delete") {
        const ok = await confirm({ title: t("删除账号"), body: <>{rich(t("将永久删除 {b}，凭证文件一并移除，无法恢复。"), { b: <strong>{accountName(a)}</strong> })}</>, confirmLabel: t("删除"), danger: true });
        if (!ok) return;
        await api("/admin/accounts/delete", { body: { id: a.id } });
        toast(t("已删除"));
      }
      if (kind === "reset") {
        await api("/admin/accounts/reset-cooldown", { body: { id: a.id } });
        toast(t("已清除冷却"));
      }
      if (kind === "toggle") {
        await api("/admin/accounts/toggle", { body: { id: a.id, disabled: !a.disabled } });
        toast(a.disabled ? t("已启用") : t("已禁用"));
      }
      refreshAll();
    } catch (e) {
      toast(errMessage(e), "err");
    }
  };

  const reloadAccounts = async () => {
    setBusy("reload");
    try {
      const r = await api<{ reload: { total: number; added?: string[]; removed?: string[] } }>("/admin/reload", { method: "POST" });
      const added = r.reload.added?.length ?? 0;
      const removed = r.reload.removed?.length ?? 0;
      const vars = { accounts: accountsText(r.reload.total), added, removed };
      toast(added && removed ? t("已热重载：共 {accounts}，新增 {added}，移除 {removed}", vars)
        : added ? t("已热重载：共 {accounts}，新增 {added}", vars)
        : removed ? t("已热重载：共 {accounts}，移除 {removed}", vars)
        : t("已热重载：共 {accounts}", vars));
      refreshAll();
    } catch (e) {
      toast(errMessage(e), "err");
    } finally {
      setBusy("");
    }
  };

  const exportHref = (format: "csv" | "json") => {
    const p = filterParams(query);
    p.set("format", format);
    p.set("sort", query.sort);
    p.set("order", query.order);
    return "/admin/accounts/export?" + p.toString();
  };

  const regions = summary ? Object.keys(summary.regions).sort() : [];
  const tags = summary?.tags ? Object.keys(summary.tags).sort((a, b) => a.localeCompare(b)) : [];
  const filtering = query.q || query.state.length || query.region || query.tag;
  const sortBy = (key: string) =>
    patchParams({ sort: key, order: query.sort === key && query.order === "asc" ? "desc" : "asc" });
  const pages = data?.pages ?? 1;
  const toggleRow = (id: string) => setSelected((prev) => { const n = new Set(prev); if (n.has(id)) n.delete(id); else n.add(id); return n; });

  const rowMenu = (a: Account, cd: number) => (
    <Menu label={t("{name} 的操作", { name: accountName(a) })}
      trigger={(p) => <IconButton icon="more" label={t("更多操作")} {...p} />}
      items={[
        { label: t("查看详情"), icon: "info", onSelect: () => patchParams({ acct: a.id }, false) },
        { label: t("探测出口"), icon: "globe", onSelect: () => void rowAction(a, "probe") },
        { label: t("清除冷却"), icon: "refresh", disabled: cd <= 0 && !a.last_error, onSelect: () => void rowAction(a, "reset") },
        { label: a.disabled ? t("启用") : t("禁用"), icon: "power", onSelect: () => void rowAction(a, "toggle") },
        { divider: true, label: "", onSelect: () => {} },
        { label: t("删除"), icon: "trash", danger: true, onSelect: () => void rowAction(a, "delete") },
      ]} />
  );

  return (
    <>
      <div className="page-head">
        <p className="page-sub">
          {summary ? (summary.outposts_busy
            ? t("{accounts} · {available} 个可用 · 设备记录清理中 {busy} 个", { accounts: accountsText(summary.total), available: fmtNum(summary.states.available), busy: fmtNum(summary.outposts_busy) })
            : t("{accounts} · {available} 个可用", { accounts: accountsText(summary.total), available: fmtNum(summary.states.available) })) : "\u00a0"}
        </p>
        <div className="btn-row">
          <Button icon="refresh" loading={busy === "reload"} onClick={() => void reloadAccounts()} title={t("重新读取账号目录，不中断请求")}>{t("热重载")}</Button>
          <Menu label={t("导出")} trigger={(p) => <Button icon="download" {...p}>{t("导出")}<Icon name="chevronDown" size={14} /></Button>}
            items={[
              { label: t("导出 CSV（{scope}）", { scope: filtering ? t("当前筛选") : t("全部账号") }), icon: "download", onSelect: () => { window.location.href = exportHref("csv"); } },
              { label: t("导出 JSON（{scope}）", { scope: filtering ? t("当前筛选") : t("全部账号") }), icon: "download", onSelect: () => { window.location.href = exportHref("json"); } },
            ]} />
          <Button variant="primary" icon="plus" onClick={() => setAdding(true)}>{t("添加账号")}</Button>
        </div>
      </div>

      {summary && <Alerts alerts={summary.alerts} onShow={(s) => setStates([s])} />}

      {summary && summary.total > 0 && (
        <section className="card" aria-label={t("按状态筛选")}>
          <div className="card-head">
            <div>
              <h2 className="card-title">{t("账号状态")}</h2>
              <p className="card-desc">{t("点击色块或图例，按状态筛选下方列表")}</p>
            </div>
            {query.state.length > 0 && <Button size="sm" variant="ghost" onClick={() => setStates([])}>{t("显示全部")}</Button>}
          </div>
          <div className="card-body"><PoolBar summary={summary} selected={query.state} onToggle={toggleState} /></div>
        </section>
      )}

      <section className="card table-card" aria-label={t("账号列表")}>
        <div className="toolbar">
          <SearchInput value={text} onChange={setText} placeholder={mobile ? t("搜索邮箱、名称、ID、标签") : t("搜索邮箱、名称、ID、代理、标签、备注或错误")} label={t("搜索账号")} />
          {(tags.length > 0 || query.tag) && (
            <select className="select sm" name="tag" value={query.tag} onChange={(e) => patchParams({ tag: e.target.value })} aria-label={t("标签")}>
              <option value="">{t("全部标签")}</option>
              {query.tag && !tags.includes(query.tag) && <option value={query.tag}>{query.tag}</option>}
              {tags.map((tg) => <option key={tg} value={tg}>{t("{name}（{n}）", { name: tg, n: summary!.tags![tg] })}</option>)}
            </select>
          )}
          {regions.length > 1 && (
            <select className="select sm" name="region" value={query.region} onChange={(e) => patchParams({ region: e.target.value })} aria-label={t("区域")}>
              <option value="">{t("全部区域")}</option>
              {regions.map((r) => <option key={r} value={r}>{t("{name}（{n}）", { name: r, n: summary!.regions[r] })}</option>)}
            </select>
          )}
          <select className="select sm" name="sort" value={query.sort} onChange={(e) => patchParams({ sort: e.target.value, order: "asc" })} aria-label={t("排序")}>
            {SORTS.map((s) => <option key={s.value} value={s.value}>{s.label}</option>)}
          </select>
          <IconButton icon={query.order === "asc" ? "sortAsc" : "sortDesc"} label={query.order === "asc" ? t("升序，点击改为降序") : t("降序，点击改为升序")} onClick={() => patchParams({ order: query.order === "asc" ? "desc" : "asc" })} />
          {filtering ? <Button size="sm" variant="ghost" onClick={() => { setText(""); setParams((p) => { const n = new URLSearchParams(); const acct = p.get("acct"); if (acct) n.set("acct", acct); return n; }, { replace: true }); }}>{t("清除筛选")}</Button> : null}
          <span className="toolbar-meta">{data ? (filtering ? t("{n} 个匹配", { n: fmtNum(matched) }) : t("{n} 个", { n: fmtNum(matched) })) : ""}</span>
          {!mobile && (
            <Menu label={t("显示的列")} trigger={(p) => <Button size="sm" icon="sliders" title={t("选择要显示的列")} {...p}>{t("列")}</Button>}
              items={OPTIONAL_COLS.map((c) => ({ label: c.label, checked: cols[c.key], keepOpen: true, onSelect: () => toggleCol(c.key) }))} />
          )}
        </div>

        {list.error && !data && <div className="card-body"><ErrorLine onRetry={list.reload}>{list.error}</ErrorLine></div>}

        {count > 0 && (
          <div className="select-banner" role="status">
            {allMatching ? (
              <>{rich(t("已选择全部 {b} 个匹配账号。"), { b: <strong>{fmtNum(matched)}</strong> })} <button type="button" className="link" onClick={clearSelection}>{t("清除选择")}</button></>
            ) : pageAll && matched > rows.length ? (
              <>{rich(t("已选择本页 {b} 个账号。"), { b: <strong>{rows.length}</strong> })} <button type="button" className="link" onClick={() => setAllMatching(true)}>{t("选择全部 {n} 个匹配账号", { n: fmtNum(matched) })}</button></>
            ) : (
              <>{rich(t("已选择 {b} 个账号。"), { b: <strong>{count}</strong> })} <button type="button" className="link" onClick={clearSelection}>{t("清除选择")}</button></>
            )}
          </div>
        )}

        <div className={`table-wrap${list.loading && data ? " is-loading" : ""}`}>
          {mobile ? (
            <>
              {rows.length > 0 && (
                <div className="acct-cards-head">
                  <Checkbox name="select-page" label={t("选择本页全部账号")} checked={pageAll} indeterminate={!pageAll && pageSome} onChange={togglePage} />
                  <span className="t-caption">{t("全选本页")}</span>
                </div>
              )}
              <ul className="acct-cards">
                {rows.map((a) => {
                  const cd = Math.max(0, a.cooldown_remaining_sec - elapsed);
                  const on = selected.has(a.id) || allMatching;
                  const sub = stateSub(a, cd);
                  const plan = formatPlanName(a.quota) || formatEdition(a.edition);
                  return (
                    <li key={a.id} className={`acct-card${on ? " is-selected" : ""}${a.state === "disabled" ? " is-dim" : ""}`}>
                      <Checkbox name="select-account" label={t("选择 {name}", { name: accountName(a) })} checked={on} disabled={allMatching} onChange={() => toggleRow(a.id)} />
                      <div className="acct-card-body" onClick={() => patchParams({ acct: a.id }, false)}>
                        <div className="acct-card-name truncate" title={a.id}>{accountName(a)}</div>
                        <div className="acct-card-line">
                          <StateBadge state={a.state} />
                          {plan && <span className="tag">{plan}</span>}
                          {a.bound_key && <span className="tag">{t("独占 Key #{id}", { id: a.bound_key.id })}</span>}
                          {a.quota?.monthly_limit ? (
                            <span className="acct-card-quota" title={t("月度配额 {used}/{limit}", { used: fmtNum(a.quota.monthly_used), limit: fmtNum(a.quota.monthly_limit) })}>
                              <Meter value={pct(a.quota.monthly_used ?? 0, a.quota.monthly_limit)} label={t("月度配额已用 {used}/{limit}", { used: fmtNum(a.quota.monthly_used), limit: fmtNum(a.quota.monthly_limit) })} />
                              <span className="mono t-muted">{pct(a.quota.monthly_used ?? 0, a.quota.monthly_limit)}%</span>
                            </span>
                          ) : a.quota ? (
                            <span className="cell-sub">{a.quota.monthly_soft ? t("已用 {used} · 无上限", { used: fmtNum(a.quota.monthly_used) }) : t("无月度配额")}</span>
                          ) : <span className="cell-sub">{t("配额未拉取")}</span>}
                        </div>
                        {sub && <div className="cell-sub">{sub}</div>}
                        {(a.tags?.length ?? 0) > 0 && (
                          <div className="tag-row">
                            {a.tags!.map((tg) => (
                              <button key={tg} type="button" className="tag-chip" title={t("只看标签“{tag}”", { tag: tg })}
                                onClick={(e) => { e.stopPropagation(); patchParams({ tag: tg }); }}>{tg}</button>
                            ))}
                          </div>
                        )}
                      </div>
                      {rowMenu(a, cd)}
                    </li>
                  );
                })}
              </ul>
            </>
          ) : (
          <table className="data accounts-table">
            <thead>
              <tr>
                <th className="col-check">
                  <Checkbox name="select-page" label={t("选择本页全部账号")} checked={pageAll} indeterminate={!pageAll && pageSome} onChange={togglePage} disabled={rows.length === 0} />
                </th>
                <Th label={t("账号")} k="email" query={query} onSort={sortBy} />
                <Th label={t("状态")} k="state" query={query} onSort={sortBy} />
                <Th label={t("月度配额")} k="monthly_percent" query={query} onSort={sortBy} />
                <Th label={t("会话配额")} k="session_percent" query={query} onSort={sortBy} cls="col-hide-md" />
                {cols.proxy && <th>{t("出口代理")}</th>}
                {cols.token && <Th label="Token" k="access_expires" query={query} onSort={sortBy} />}
                {cols.preload && <Th label={t("技能装载")} k="preload_miss" query={query} onSort={sortBy} />}
                <th aria-label={t("操作")} />
              </tr>
            </thead>
            <tbody>
              {rows.map((a) => {
                const cd = Math.max(0, a.cooldown_remaining_sec - elapsed);
                const on = selected.has(a.id) || allMatching;
                const plan = formatPlanName(a.quota) || formatEdition(a.edition);
                return (
                  <tr key={a.id} className={`row-link${on ? " is-selected" : ""}${a.state === "disabled" ? " is-dim" : ""}`}
                    onClick={() => patchParams({ acct: a.id }, false)}>
                    <td className="col-check" onClick={(e) => e.stopPropagation()}>
                      <Checkbox name="select-account" label={t("选择 {name}", { name: accountName(a) })} checked={on} disabled={allMatching} onChange={() => toggleRow(a.id)} />
                    </td>
                    <td>
                      <div className="cell-main truncate acct-name" title={a.id}><button type="button" className="name-btn" onClick={() => patchParams({ acct: a.id }, false)}>{accountName(a)}</button></div>
                      <div className="cell-sub truncate acct-name">{a.email && a.display_name ? a.display_name : a.region}</div>
                      {(a.tags?.length ?? 0) > 0 && (
                        <div className="tag-row">
                          {a.tags!.map((tg) => (
                            <button key={tg} type="button" className="tag-chip" title={t("只看标签“{tag}”", { tag: tg })}
                              onClick={(e) => { e.stopPropagation(); patchParams({ tag: tg }); }}>{tg}</button>
                          ))}
                        </div>
                      )}
                    </td>
                    <td>
                      <div className="state-cell-line">
                        <StateBadge state={a.state} />
                        {plan && <span className="tag">{plan}</span>}
                        {a.bound_key && <span className="tag">{t("独占 Key #{id}", { id: a.bound_key.id })}</span>}
                      </div>
                      <div className="cell-sub">{stateSub(a, cd)}</div>
                    </td>
                    <td><QuotaCell quota={a.quota} age={a.quota_age_sec} /></td>
                    <td className="col-hide-md"><QuotaCell used={a.quota?.session_used} limit={a.quota?.session_limit} /></td>
                    {cols.proxy && <td><span className={`mono proxy-cell truncate${a.proxy ? "" : " t-muted"}`} title={a.proxy}>{a.proxy ? a.proxy.replace(/^[a-z0-9+]+:\/\//i, "") : t("直连")}</span></td>}
                    {cols.token && <td className="mono">{a.access_expires_in_sec > 0 ? fmtShortDuration(a.access_expires_in_sec) : <span className="t-muted">{t("待刷新")}</span>}</td>}
                    {cols.preload && (
                      <td className="mono">
                        {a.preload ? <span className={a.preload.miss_percent >= 50 ? "t-warn" : ""} title={t("最近首轮 {n} 次", { n: a.preload.samples.toFixed(1) })}>{t("落空 {percent}%", { percent: a.preload.miss_percent })}</span> : <span className="t-muted">--</span>}
                      </td>
                    )}
                    <td className="col-actions" onClick={(e) => e.stopPropagation()}>{rowMenu(a, cd)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
          )}
          {data && rows.length === 0 && (
            filtering ? (
              <Empty title={t("没有符合条件的账号")}>{rich(t("换个关键词，或 {clear}。"), { clear: <button type="button" className="link" onClick={() => { setText(""); setParams(new URLSearchParams(), { replace: true }); }}>{t("清除筛选")}</button> })}</Empty>
            ) : (
              <Empty title={t("还没有账号")}>{t("点击右上角「添加账号」登录或导入第一个账号。")}</Empty>
            )
          )}
          {!data && list.loading && <div className="skeleton-rows">{Array.from({ length: 8 }, (_, i) => <div key={i} className="skeleton" />)}</div>}
        </div>

        {data && matched > 0 && (
          <div className="pager">
            <span className="t-caption">{t("第 {from}–{to} 个，共 {total} 个", { from: (data.page - 1) * data.page_size + 1, to: Math.min(data.page * data.page_size, matched), total: fmtNum(matched) })}</span>
            <span className="grow" />
            <label className="t-caption pager-size">{t("每页")}
              <select className="select sm" name="page-size" value={query.size} onChange={(e) => patchParams({ size: e.target.value })}>
                {SIZES.map((s) => <option key={s} value={s}>{s}</option>)}
              </select>
            </label>
            <IconButton icon="chevronLeft" label={t("上一页")} disabled={query.page <= 1} onClick={() => patchParams({ page: String(query.page - 1) }, false)} />
            <span className="mono pager-page">{Math.min(query.page, pages)} / {pages}</span>
            <IconButton icon="chevronRight" label={t("下一页")} disabled={query.page >= pages} onClick={() => patchParams({ page: String(query.page + 1) }, false)} />
          </div>
        )}
      </section>

      {count > 0 && (
        <div className="bulkbar" role="toolbar" aria-label={t("批量操作")}>
          <span className="bulk-count">{rich(t("{b} 个已选"), { b: <strong>{fmtNum(count)}</strong> })}</span>
          <Button size="sm" disabled={!!busy} loading={busy === "enable"} onClick={() => void askBulk("enable", t("启用"), t("启用账号"))}>{t("启用")}</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "disable"} onClick={() => void askBulk("disable", t("禁用"), t("禁用账号"))}>{t("禁用")}</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "reset-cooldown"} onClick={() => void askBulk("reset-cooldown", t("清除冷却"), t("清除冷却"))}>{t("清除冷却")}</Button>
          <Button size="sm" disabled={!!busy} onClick={() => setBulkProxy(true)}>{t("设置代理")}</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "refresh-usage"} onClick={() => void bulk("refresh-usage", t("刷新配额"))}>{busy === "refresh-usage" && progress ? progress : t("刷新配额")}</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "clean-outposts"} onClick={() => void cleanOutposts()}>{t("清理设备记录")}</Button>
          <Button size="sm" variant="danger-ghost" disabled={!!busy} loading={busy === "delete"} onClick={() => void askBulk("delete", t("删除"), t("删除账号"), true)}>{t("删除")}</Button>
          <IconButton icon="x" label={t("取消选择")} onClick={clearSelection} />
        </div>
      )}

      <ProxyDialog
        open={bulkProxy}
        title={t("批量设置出口代理")}
        scope={t("将修改 {scope} 的出口代理。", { scope: scopeText() })}
        onClose={() => setBulkProxy(false)}
        onSubmit={async (v: string) => { await bulk("set-proxy", t("设置代理"), { proxy_url: v }); }}
      />
      <AccountDrawer id={openId} onClose={() => patchParams({ acct: null }, false)} onChanged={refreshAll} />
      <AddAccountDialog open={adding} onClose={() => setAdding(false)} onDone={refreshAll} />
    </>
  );
}

function stateSub(a: Account, cd: number): string {
  if (a.state === "auth") return a.auth_state === "suspended" ? t("账号被封") : a.auth_state === "revoked" ? t("令牌已撤销") : t("认证失败");
  if (a.state === "monthly_quota") return a.quota?.monthly_resets_at ? t("{date} 重置", { date: fmtFullDateTime(a.quota.monthly_resets_at).slice(5, 10) }) : cd > 0 ? t("剩 {duration}", { duration: fmtShortDuration(cd) }) : "";
  if (cd > 0) return t("剩 {duration}", { duration: fmtShortDuration(cd) });
  return "";
}

function QuotaCell({ quota, used, limit, age }: { quota?: QuotaInfo; used?: number; limit?: number; age?: number }) {
  if (quota) {
    used = quota.monthly_used ?? 0;
    limit = quota.monthly_limit ?? 0;
    if (!limit) {
      return <span className="t-muted">{quota.monthly_soft ? t("已用 {used} · 无上限", { used: fmtNum(used) }) : t("无月度配额")}</span>;
    }
  } else if (used === undefined || !limit) {
    return <span className="t-muted">{t("未拉取")}</span>;
  }
  const p = pct(used ?? 0, limit ?? 0);
  return (
    <div className="quota-cell">
      <div className="row-between"><span className="mono">{fmtNum(used)}<span className="t-muted">/{fmtNum(limit)}</span></span><span className="mono t-muted">{p}%</span></div>
      <Meter value={p} label={t("配额已用")} />
      {age !== undefined && age > 0 && <div className="cell-sub">{t("读数 {n} 分钟前", { n: Math.max(1, Math.round(age / 60)) })}</div>}
    </div>
  );
}

function Th({ label, k, query, onSort, cls }: { label: string; k: string; query: Query; onSort: (k: string) => void; cls?: string }) {
  const active = query.sort === k;
  return (
    <th className={cls} aria-sort={active ? (query.order === "asc" ? "ascending" : "descending") : "none"}>
      <button type="button" className={`th-sort${active ? " active" : ""}`} onClick={() => onSort(k)}>
        {label}
        <Icon name={active ? (query.order === "asc" ? "sortAsc" : "sortDesc") : "upDown"} size={13} />
      </button>
    </th>
  );
}
