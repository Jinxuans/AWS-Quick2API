import { useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { api, errMessage } from "../api";
import { useApp, usePoll } from "../store";
import type { Account, AccountList, AccountState, BulkResult, PoolSummary } from "../types";
import { STATE_LABEL, STATE_ORDER, accountName, fmtFullDateTime, fmtNum, fmtShortDuration, pct } from "../format";
import { Alerts } from "../components/Alerts";
import { Icon } from "../components/Icon";
import { PoolBar } from "../components/PoolBar";
import { Button, Checkbox, Empty, ErrorLine, IconButton, Menu, Meter, SearchInput, StateBadge, useDebounced, useMediaQuery, useNow } from "../components/ui";
import { AccountDrawer } from "./AccountDrawer";
import { AddAccountDialog } from "./AddAccountDialog";
import { ProxyDialog } from "./ProxyDialog";

const SORTS: { value: string; label: string }[] = [
  { value: "state", label: "状态" },
  { value: "email", label: "账号" },
  { value: "monthly_percent", label: "月配额用量" },
  { value: "session_percent", label: "会话配额用量" },
  { value: "cooldown", label: "冷却剩余" },
  { value: "access_expires", label: "Token 剩余" },
  { value: "preload_miss", label: "技能装载落空" },
];
const SIZES = [20, 25, 50, 100, 200];

/** Secondary columns: hidden until asked for (the drawer shows them all). */
const OPTIONAL_COLS = [
  { key: "proxy", label: "出口代理" },
  { key: "token", label: "Token 剩余" },
  { key: "preload", label: "技能装载" },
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
    if (query.state.length) parts.push(query.state.map((s) => STATE_LABEL[s]).join("、"));
    if (query.region) parts.push(query.region);
    if (query.tag) parts.push(`标签“${query.tag}”`);
    if (query.q) parts.push(`含“${query.q}”`);
    return parts.length ? `当前筛选：${parts.join(" · ")}` : "当前没有筛选，即全部账号";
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
      for (const t of calls) {
        if (action === "refresh-usage") setProgress(`${verb} ${done}/${"ids" in target ? target.ids.length : "?"}`);
        const r = await api<BulkResult>("/admin/accounts/bulk", { body: { action, ...t, ...extra } });
        total = {
          ...total,
          requested: total.requested + r.requested,
          succeeded: total.succeeded + r.succeeded,
          changed: total.changed + r.changed,
          skipped: total.skipped + r.skipped,
          failed: [...total.failed, ...r.failed].slice(0, 50),
        };
        done += "ids" in t ? t.ids.length : 0;
      }
      const failedN = total.failed.length;
      if (action === "clean-outposts") {
        const skip = total.skipped ? `；跳过 ${fmtNum(total.skipped)} 个（正在清理、已禁用或需重新登录）` : "";
        toast(total.succeeded ? `已开始清理 ${fmtNum(total.succeeded)} 个账号的设备记录，在后台进行${skip}` : `没有可清理的账号${skip}`, total.succeeded ? "ok" : "err");
      } else {
        const parts = [`成功 ${fmtNum(total.succeeded)}`];
        if (total.changed !== total.succeeded) parts.push(`实际变更 ${fmtNum(total.changed)}`);
        if (total.skipped) parts.push(`跳过 ${fmtNum(total.skipped)}`);
        if (failedN) parts.push(`失败 ${fmtNum(failedN)}`);
        toast(`${verb}：${parts.join("，")}${failedN ? `（${total.failed[0].error}）` : ""}`, failedN ? "err" : "ok");
      }
      clearSelection();
      refreshAll();
    } catch (e) {
      toast(`${verb}失败：${errMessage(e)}`, "err");
    } finally {
      setBusy("");
      setProgress("");
    }
  };

  const scopeText = () => (allMatching ? `全部 ${fmtNum(matched)} 个匹配账号（${filterDesc()}）` : `所选 ${fmtNum(selected.size)} 个账号`);

  const askBulk = async (action: string, verb: string, title: string, danger = false) => {
    const ok = await confirm({
      title,
      body: <><p>{verb}<strong> {scopeText()}</strong>。</p>{danger && <p>此操作无法撤销。</p>}</>,
      confirmLabel: verb,
      danger,
    });
    if (ok) await bulk(action, verb);
  };

  const cleanOutposts = async () => {
    const ok = await confirm({
      title: "清理设备记录",
      body: (
        <>
          <p>清理 <strong>{scopeText()}</strong> 里已确认无用的设备记录。</p>
          <p>只删离线超过 1 小时的网关设备和空记录；官方客户端、在线设备、其他名字的记录和本网关仍在用的会话不会动。已禁用、需重新登录和正在清理的账号会跳过。</p>
          <p>同时清理 4 个账号，单个账号每条约 2 秒；在后台进行，关掉页面也会继续。</p>
        </>
      ),
      confirmLabel: "开始清理",
      danger: true,
    });
    if (ok) await bulk("clean-outposts", "清理设备记录");
  };

  /* single-row actions */
  const rowAction = async (a: Account, kind: "probe" | "reset" | "toggle" | "delete") => {
    try {
      if (kind === "probe") {
        const r = await api<{ egress_ip: string; latency_ms: number }>("/admin/accounts/probe-proxy", { body: { id: a.id } });
        toast(`${accountName(a)} 出口 ${r.egress_ip} · ${r.latency_ms}ms`);
        return;
      }
      if (kind === "delete") {
        const ok = await confirm({ title: "删除账号", body: <>将永久删除 <strong>{accountName(a)}</strong>，凭证文件一并移除，无法恢复。</>, confirmLabel: "删除", danger: true });
        if (!ok) return;
        await api("/admin/accounts/delete", { body: { id: a.id } });
        toast("已删除");
      }
      if (kind === "reset") {
        await api("/admin/accounts/reset-cooldown", { body: { id: a.id } });
        toast("已清除冷却");
      }
      if (kind === "toggle") {
        await api("/admin/accounts/toggle", { body: { id: a.id, disabled: !a.disabled } });
        toast(a.disabled ? "已启用" : "已禁用");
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
      toast(`已热重载：共 ${r.reload.total} 个账号${r.reload.added?.length ? `，新增 ${r.reload.added.length}` : ""}${r.reload.removed?.length ? `，移除 ${r.reload.removed.length}` : ""}`);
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
    <Menu label={`${accountName(a)} 的操作`}
      trigger={(p) => <IconButton icon="more" label="更多操作" {...p} />}
      items={[
        { label: "查看详情", icon: "info", onSelect: () => patchParams({ acct: a.id }, false) },
        { label: "探测出口", icon: "globe", onSelect: () => void rowAction(a, "probe") },
        { label: "清除冷却", icon: "refresh", disabled: cd <= 0 && !a.last_error, onSelect: () => void rowAction(a, "reset") },
        { label: a.disabled ? "启用" : "禁用", icon: "power", onSelect: () => void rowAction(a, "toggle") },
        { divider: true, label: "", onSelect: () => {} },
        { label: "删除", icon: "trash", danger: true, onSelect: () => void rowAction(a, "delete") },
      ]} />
  );

  return (
    <>
      <div className="page-head">
        <p className="page-sub">
          {summary ? `${fmtNum(summary.total)} 个账号 · ${fmtNum(summary.states.available)} 个可用${summary.outposts_busy ? ` · 设备记录清理中 ${fmtNum(summary.outposts_busy)} 个` : ""}` : "\u00a0"}
        </p>
        <div className="btn-row">
          <Button icon="refresh" loading={busy === "reload"} onClick={() => void reloadAccounts()} title="重新读取账号目录，不中断请求">热重载</Button>
          <Menu label="导出" trigger={(p) => <Button icon="download" {...p}>导出<Icon name="chevronDown" size={14} /></Button>}
            items={[
              { label: `导出 CSV（${filtering ? "当前筛选" : "全部账号"}）`, icon: "download", onSelect: () => { window.location.href = exportHref("csv"); } },
              { label: `导出 JSON（${filtering ? "当前筛选" : "全部账号"}）`, icon: "download", onSelect: () => { window.location.href = exportHref("json"); } },
            ]} />
          <Button variant="primary" icon="plus" onClick={() => setAdding(true)}>添加账号</Button>
        </div>
      </div>

      {summary && <Alerts alerts={summary.alerts} onShow={(s) => setStates([s])} />}

      {summary && summary.total > 0 && (
        <section className="card" aria-label="按状态筛选">
          <div className="card-head">
            <div>
              <h2 className="card-title">账号状态</h2>
              <p className="card-desc">点击色块或图例，按状态筛选下方列表</p>
            </div>
            {query.state.length > 0 && <Button size="sm" variant="ghost" onClick={() => setStates([])}>显示全部</Button>}
          </div>
          <div className="card-body"><PoolBar summary={summary} selected={query.state} onToggle={toggleState} /></div>
        </section>
      )}

      <section className="card table-card" aria-label="账号列表">
        <div className="toolbar">
          <SearchInput value={text} onChange={setText} placeholder={mobile ? "搜索邮箱、名称、ID、标签" : "搜索邮箱、名称、ID、代理、标签、备注或错误"} label="搜索账号" />
          {(tags.length > 0 || query.tag) && (
            <select className="select sm" name="tag" value={query.tag} onChange={(e) => patchParams({ tag: e.target.value })} aria-label="标签">
              <option value="">全部标签</option>
              {query.tag && !tags.includes(query.tag) && <option value={query.tag}>{query.tag}</option>}
              {tags.map((t) => <option key={t} value={t}>{t}（{summary!.tags![t]}）</option>)}
            </select>
          )}
          {regions.length > 1 && (
            <select className="select sm" name="region" value={query.region} onChange={(e) => patchParams({ region: e.target.value })} aria-label="区域">
              <option value="">全部区域</option>
              {regions.map((r) => <option key={r} value={r}>{r}（{summary!.regions[r]}）</option>)}
            </select>
          )}
          <select className="select sm" name="sort" value={query.sort} onChange={(e) => patchParams({ sort: e.target.value, order: "asc" })} aria-label="排序">
            {SORTS.map((s) => <option key={s.value} value={s.value}>按{s.label}排序</option>)}
          </select>
          <IconButton icon={query.order === "asc" ? "sortAsc" : "sortDesc"} label={query.order === "asc" ? "升序，点击改为降序" : "降序，点击改为升序"} onClick={() => patchParams({ order: query.order === "asc" ? "desc" : "asc" })} />
          {filtering ? <Button size="sm" variant="ghost" onClick={() => { setText(""); setParams((p) => { const n = new URLSearchParams(); const acct = p.get("acct"); if (acct) n.set("acct", acct); return n; }, { replace: true }); }}>清除筛选</Button> : null}
          <span className="toolbar-meta">{data ? `${fmtNum(matched)} 个${filtering ? "匹配" : ""}` : ""}</span>
          {!mobile && (
            <Menu label="显示的列" trigger={(p) => <Button size="sm" icon="sliders" title="选择要显示的列" {...p}>列</Button>}
              items={OPTIONAL_COLS.map((c) => ({ label: c.label, checked: cols[c.key], keepOpen: true, onSelect: () => toggleCol(c.key) }))} />
          )}
        </div>

        {list.error && !data && <div className="card-body"><ErrorLine onRetry={list.reload}>{list.error}</ErrorLine></div>}

        {count > 0 && (
          <div className="select-banner" role="status">
            {allMatching ? (
              <>已选择全部 <strong>{fmtNum(matched)}</strong> 个匹配账号。<button type="button" className="link" onClick={clearSelection}>清除选择</button></>
            ) : pageAll && matched > rows.length ? (
              <>已选择本页 <strong>{rows.length}</strong> 个账号。<button type="button" className="link" onClick={() => setAllMatching(true)}>选择全部 {fmtNum(matched)} 个匹配账号</button></>
            ) : (
              <>已选择 <strong>{count}</strong> 个账号。<button type="button" className="link" onClick={clearSelection}>清除选择</button></>
            )}
          </div>
        )}

        <div className={`table-wrap${list.loading && data ? " is-loading" : ""}`}>
          {mobile ? (
            <>
              {rows.length > 0 && (
                <div className="acct-cards-head">
                  <Checkbox name="select-page" label="选择本页全部账号" checked={pageAll} indeterminate={!pageAll && pageSome} onChange={togglePage} />
                  <span className="t-caption">全选本页</span>
                </div>
              )}
              <ul className="acct-cards">
                {rows.map((a) => {
                  const cd = Math.max(0, a.cooldown_remaining_sec - elapsed);
                  const on = selected.has(a.id) || allMatching;
                  const sub = stateSub(a, cd);
                  return (
                    <li key={a.id} className={`acct-card${on ? " is-selected" : ""}${a.state === "disabled" ? " is-dim" : ""}`}>
                      <Checkbox name="select-account" label={`选择 ${accountName(a)}`} checked={on} disabled={allMatching} onChange={() => toggleRow(a.id)} />
                      <div className="acct-card-body" onClick={() => patchParams({ acct: a.id }, false)}>
                        <div className="acct-card-name truncate" title={a.id}>{accountName(a)}</div>
                        <div className="acct-card-line">
                          <StateBadge state={a.state} />
                          {a.quota?.monthly_limit ? (
                            <span className="acct-card-quota" title={`月度配额 ${fmtNum(a.quota.monthly_used)}/${fmtNum(a.quota.monthly_limit)}`}>
                              <Meter value={pct(a.quota.monthly_used ?? 0, a.quota.monthly_limit)} label={`月度配额已用 ${fmtNum(a.quota.monthly_used)}/${fmtNum(a.quota.monthly_limit)}`} />
                              <span className="mono t-muted">{pct(a.quota.monthly_used ?? 0, a.quota.monthly_limit)}%</span>
                            </span>
                          ) : <span className="cell-sub">配额未拉取</span>}
                        </div>
                        {sub && <div className="cell-sub">{sub}</div>}
                        {(a.tags?.length ?? 0) > 0 && (
                          <div className="tag-row">
                            {a.tags!.map((t) => (
                              <button key={t} type="button" className="tag-chip" title={`只看标签“${t}”`}
                                onClick={(e) => { e.stopPropagation(); patchParams({ tag: t }); }}>{t}</button>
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
                  <Checkbox name="select-page" label="选择本页全部账号" checked={pageAll} indeterminate={!pageAll && pageSome} onChange={togglePage} disabled={rows.length === 0} />
                </th>
                <Th label="账号" k="email" query={query} onSort={sortBy} />
                <Th label="状态" k="state" query={query} onSort={sortBy} />
                <Th label="月度配额" k="monthly_percent" query={query} onSort={sortBy} />
                <Th label="会话配额" k="session_percent" query={query} onSort={sortBy} cls="col-hide-md" />
                {cols.proxy && <th>出口代理</th>}
                {cols.token && <Th label="Token" k="access_expires" query={query} onSort={sortBy} />}
                {cols.preload && <Th label="技能装载" k="preload_miss" query={query} onSort={sortBy} />}
                <th aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {rows.map((a) => {
                const cd = Math.max(0, a.cooldown_remaining_sec - elapsed);
                const on = selected.has(a.id) || allMatching;
                return (
                  <tr key={a.id} className={`row-link${on ? " is-selected" : ""}${a.state === "disabled" ? " is-dim" : ""}`}
                    onClick={() => patchParams({ acct: a.id }, false)}>
                    <td className="col-check" onClick={(e) => e.stopPropagation()}>
                      <Checkbox name="select-account" label={`选择 ${accountName(a)}`} checked={on} disabled={allMatching} onChange={() => toggleRow(a.id)} />
                    </td>
                    <td>
                      <div className="cell-main truncate acct-name" title={a.id}><button type="button" className="name-btn" onClick={() => patchParams({ acct: a.id }, false)}>{accountName(a)}</button></div>
                      <div className="cell-sub truncate acct-name">{a.email && a.display_name ? a.display_name : a.region}</div>
                      {(a.tags?.length ?? 0) > 0 && (
                        <div className="tag-row">
                          {a.tags!.map((t) => (
                            <button key={t} type="button" className="tag-chip" title={`只看标签“${t}”`}
                              onClick={(e) => { e.stopPropagation(); patchParams({ tag: t }); }}>{t}</button>
                          ))}
                        </div>
                      )}
                    </td>
                    <td>
                      <StateBadge state={a.state} />
                      <div className="cell-sub">{stateSub(a, cd)}</div>
                    </td>
                    <td><QuotaCell used={a.quota?.monthly_used} limit={a.quota?.monthly_limit} age={a.quota_age_sec} /></td>
                    <td className="col-hide-md"><QuotaCell used={a.quota?.session_used} limit={a.quota?.session_limit} /></td>
                    {cols.proxy && <td><span className={`mono proxy-cell truncate${a.proxy ? "" : " t-muted"}`} title={a.proxy}>{a.proxy ? a.proxy.replace(/^[a-z0-9+]+:\/\//i, "") : "直连"}</span></td>}
                    {cols.token && <td className="mono">{a.access_expires_in_sec > 0 ? fmtShortDuration(a.access_expires_in_sec) : <span className="t-muted">待刷新</span>}</td>}
                    {cols.preload && (
                      <td className="mono">
                        {a.preload ? <span className={a.preload.miss_percent >= 50 ? "t-warn" : ""} title={`最近首轮 ${a.preload.samples.toFixed(1)} 次`}>落空 {a.preload.miss_percent}%</span> : <span className="t-muted">--</span>}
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
              <Empty title="没有符合条件的账号">换个关键词，或 <button type="button" className="link" onClick={() => { setText(""); setParams(new URLSearchParams(), { replace: true }); }}>清除筛选</button>。</Empty>
            ) : (
              <Empty title="还没有账号">点击右上角「添加账号」登录或导入第一个账号。</Empty>
            )
          )}
          {!data && list.loading && <div className="skeleton-rows">{Array.from({ length: 8 }, (_, i) => <div key={i} className="skeleton" />)}</div>}
        </div>

        {data && matched > 0 && (
          <div className="pager">
            <span className="t-caption">第 {(data.page - 1) * data.page_size + 1}–{Math.min(data.page * data.page_size, matched)} 个，共 {fmtNum(matched)} 个</span>
            <span className="grow" />
            <label className="t-caption pager-size">每页
              <select className="select sm" name="page-size" value={query.size} onChange={(e) => patchParams({ size: e.target.value })}>
                {SIZES.map((s) => <option key={s} value={s}>{s}</option>)}
              </select>
            </label>
            <IconButton icon="chevronLeft" label="上一页" disabled={query.page <= 1} onClick={() => patchParams({ page: String(query.page - 1) }, false)} />
            <span className="mono pager-page">{Math.min(query.page, pages)} / {pages}</span>
            <IconButton icon="chevronRight" label="下一页" disabled={query.page >= pages} onClick={() => patchParams({ page: String(query.page + 1) }, false)} />
          </div>
        )}
      </section>

      {count > 0 && (
        <div className="bulkbar" role="toolbar" aria-label="批量操作">
          <span className="bulk-count"><strong>{fmtNum(count)}</strong> 个已选</span>
          <Button size="sm" disabled={!!busy} loading={busy === "enable"} onClick={() => void askBulk("enable", "启用", "启用账号")}>启用</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "disable"} onClick={() => void askBulk("disable", "禁用", "禁用账号")}>禁用</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "reset-cooldown"} onClick={() => void askBulk("reset-cooldown", "清除冷却", "清除冷却")}>清除冷却</Button>
          <Button size="sm" disabled={!!busy} onClick={() => setBulkProxy(true)}>设置代理</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "refresh-usage"} onClick={() => void bulk("refresh-usage", "刷新配额")}>{busy === "refresh-usage" && progress ? progress : "刷新配额"}</Button>
          <Button size="sm" disabled={!!busy} loading={busy === "clean-outposts"} onClick={() => void cleanOutposts()}>清理设备记录</Button>
          <Button size="sm" variant="danger-ghost" disabled={!!busy} loading={busy === "delete"} onClick={() => void askBulk("delete", "删除", "删除账号", true)}>删除</Button>
          <IconButton icon="x" label="取消选择" onClick={clearSelection} />
        </div>
      )}

      <ProxyDialog
        open={bulkProxy}
        title="批量设置出口代理"
        scope={`将修改 ${scopeText()} 的出口代理。`}
        onClose={() => setBulkProxy(false)}
        onSubmit={async (v: string) => { await bulk("set-proxy", "设置代理", { proxy_url: v }); }}
      />
      <AccountDrawer id={openId} onClose={() => patchParams({ acct: null }, false)} onChanged={refreshAll} />
      <AddAccountDialog open={adding} onClose={() => setAdding(false)} onDone={refreshAll} />
    </>
  );
}

function stateSub(a: Account, cd: number): string {
  if (a.state === "auth") return a.auth_state === "suspended" ? "账号被封" : a.auth_state === "revoked" ? "令牌已撤销" : "认证失败";
  if (a.state === "monthly_quota") return a.quota?.monthly_resets_at ? `${fmtFullDateTime(a.quota.monthly_resets_at).slice(5, 10)} 重置` : cd > 0 ? `剩 ${fmtShortDuration(cd)}` : "";
  if (cd > 0) return `剩 ${fmtShortDuration(cd)}`;
  return "";
}

function QuotaCell({ used, limit, age }: { used?: number; limit?: number; age?: number }) {
  if (used === undefined || !limit) return <span className="t-muted">未拉取</span>;
  const p = pct(used, limit);
  return (
    <div className="quota-cell">
      <div className="row-between"><span className="mono">{fmtNum(used)}<span className="t-muted">/{fmtNum(limit)}</span></span><span className="mono t-muted">{p}%</span></div>
      <Meter value={p} label="配额已用" />
      {age !== undefined && age > 0 && <div className="cell-sub">读数 {Math.max(1, Math.round(age / 60))} 分钟前</div>}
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
