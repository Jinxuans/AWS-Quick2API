---
version: 1
slug: "web"
primary_target: "web"
related_targets: []
---

# Surface brief: quick2api admin console (web/)

Mode: Operate. Visitor: the operator of a self-hosted gateway with a pool of hundreds of Amazon Quick accounts. Job: confirm health, find problem accounts, act in bulk, inspect requests, tune config.

Constraints: PRODUCT.md. Pinned by the owner: CPAMC's look (Prussian-blue accent, paper light theme, ink dark theme, left sidebar). A pinned direction beats the roll; no concept-seed was run.

## Direction contract

THESIS: A pool console, not a card wall. The shell is CPAMC's (left sidebar, paper ground, Prussian-blue accent); the pool of hundreds of accounts is read as one dense, filterable, sortable, paginated table with a detail drawer and a bulk-action bar. Refuses: one tall card per account, a top tab bar, a black-and-white monochrome shell, a modal for every task.

OWN-WORLD: Page paper #efece5, card #fbfaf6, sidebar #e8e5dd, ink #16161a, accent Prussian blue #0e3f66 (dark theme: ink #151412 ground, #16171b card, accent #5fa8de text / #1d5f8f fill). Semantic success #1b7d52, warning #b45309, error #c43a2c. System UI sans (with CJK fallbacks), tabular numerals for every figure, mono only for ids, keys, logs. Radii 8px, one elevation language: 1px border, shadow only on floating layers. Standard controls everywhere.

STORY: Within one viewport the operator learns whether the gateway can serve traffic (alert strip, pool bar, KPIs) and, if not, why and when quota returns. From Accounts they filter to the problem state, select all matches, and act, with the scope stated before anything destructive runs.

FIRST VIEWPORT: Overview at 1440x900: 232px sidebar (brand, grouped nav with counts, theme and sign-out at the foot); 56px page header (title, connection pill, auto-refresh, refresh). Content: an alert strip showing real alerts first (for example "可用账号偏低 40 / 338, 下次配额重置 12-08"); then THE POOL BAR, one segmented bar spanning the content width in which every account is counted by state (available, rate limited, session quota, monthly quota, auth, disabled) with a legend of counts, each segment a link to the filtered account table; a compact KPI row (available accounts, requests, success rate, tokens and cache, average latency); then a 24h traffic chart beside model distribution; then recent requests as a table. Primary action (Add account) sits in the header.

SIGNATURE MOVE: the pool bar, reused at the top of Accounts as the state filter. It is data, not decoration: each segment width is the real count, clicking toggles the table filter.

FORM: Operate shell (sidebar + header + content), CPAMC pinned; seed: none (pinned by brief).

FINISH: unreviewed and undocumented is unfinished; this build ends with the finish review, the verdict, DESIGN.md, and every shipping raster carrying its provenance
