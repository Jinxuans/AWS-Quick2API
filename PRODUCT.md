# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Stack

React + TypeScript + Vite (user's choice, confirmed in the redesign round). The built output is embedded into the Go binary (`go:embed`) and served under `/admin/`; no separate frontend deployment.

## Users

One or a few operators who self-host quick2api and run a large pool of Amazon Quick accounts behind it (the owner's live pool holds 338 accounts, 298 of them out of monthly quota). They open the console to answer, in seconds: is the gateway healthy, how many accounts can still take traffic, when does quota come back, which accounts need attention. They also do bulk housekeeping: import or sign in accounts, enable or disable, change proxies, clear cooldowns, remove dead accounts. They read request logs and conversation detail when something fails. Sessions are short and frequent, usually on a desktop, occasionally on a phone.

## Product Purpose

quick2api is an OpenAI / Anthropic / Responses-compatible gateway in front of Amazon Quick. The console (`/admin/`) is its control surface: pool health and quota, per-model and per-account usage, request inspection, live logs, a playground, and online editing of `config.yaml`, API keys and the admin password. Success is that an operator managing hundreds of accounts finds the problem account, or confirms there is none, without scrolling through a wall of cards.

## Positioning

The only console that is aware of Quick-specific account state: monthly and session quota, cooldown kinds, first-turn skill preload misses, device records, built-in cloud skills.

## Operating Context

- Backend: Go; admin API under `/admin/*` guarded by an admin session cookie (CSRF header `X-Requested-With: quick2api-ui`) or an `admin_api_keys` key.
- Polling: status and metrics refreshed every few seconds; pool size can be several hundred accounts.
- Content is Simplified Chinese; the console has no i18n layer today.
- Reference the owner likes: router-for-me/Cli-Proxy-API-Management-Center (CPAMC), for its look and its data presentation.

## Capabilities and Constraints

- Must keep every existing console capability: overview and charts, account pool (OAuth sign-in, JSON import, live quota, proxy edit and probe, cooldown reset, enable/disable/delete, cloud skills, device records, hot reload), model statistics, request detail with logged conversation and media, runtime log viewer, playground, settings (config editor with restart/hot-apply semantics and env locks, inference/admin keys with limits, admin password, self-update).
- Secrets: the console never shows tokens; new keys are shown once; request-content endpoints stay session-only where they are today.
- CSP is `default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; img-src 'self' data:`; no inline scripts, no third-party hosts.
- Backend work in scope (confirmed): bulk account actions, server-side filtered and paginated account list with a slim payload, account export (secret-free), pool-health alerts. The existing `/admin/status` contract stays for scripts.

## Brand Commitments

Name: quick2api. Visual reference the owner pinned: CPAMC's look (Prussian-blue accent, paper-toned light theme, ink dark theme, left sidebar layout). That is the binding visual constraint.

## Evidence on Hand

- Live pool snapshot (read-only, 2026-12-05): 338 accounts, 298 in `monthly_quota` cooldown, 40 available; the accounts page is ~78,890 px tall.
- Existing console: `internal/webui/assets/{index.html,app.js,style.css}` (about 190 KB, plain JS).

## Product Principles

1. Triage first: the answer to "is anything wrong, and where" is on screen without scrolling.
2. Built for hundreds: filter, sort, paginate, select, act in bulk; never one tall card per account.
3. Honest state: show real states and times (cooldown reason, reset time), never decorative metrics.
4. Safe by default: destructive and bulk actions state their scope before they run.
5. Familiar over inventive: standard navigation, tables and controls.

## Accessibility & Inclusion

Keyboard operable, visible focus, contrast AA in both themes, respect `prefers-reduced-motion`. Color is never the only carrier of state.

_Assumptions: product facts above were inferred from README.md, the live console and the owner's brief; confirmed answers from the redesign round are the stack and the backend scope._
