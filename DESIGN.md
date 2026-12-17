---
name: quick2api console
description: A paper-and-ink operations console for a large pool of Amazon Quick accounts.
colors:
  prussian-blue: "#0e3f66"
  prussian-blue-hover: "#15507f"
  prussian-blue-night: "#5fa8de"
  prussian-fill-night: "#1d5f8f"
  page: "#fafaf9"
  card: "#ffffff"
  sidebar: "#ffffff"
  ink: "#16161a"
  ink-secondary: "#4d4c52"
  ink-tertiary: "#5f5e66"
  rule: "#e7e5e4"
  rule-strong: "#d6d3d1"
  night-page: "#151412"
  night-card: "#16171b"
  night-sidebar: "#0a0b0d"
  night-ink: "#eeeef2"
  state-available: "#1b7d52"
  state-rate-limited: "#d97706"
  state-session-quota: "#d7a414"
  state-monthly-quota: "#6f86a6"
  state-subscription-expired: "#8f5f8c"
  state-auth: "#c43a2c"
  state-disabled: "#a8a59d"
typography:
  title:
    fontFamily: "Segoe UI Variable Text, Segoe UI, system-ui, PingFang SC, Microsoft YaHei UI, sans-serif"
    fontSize: "20px"
    fontWeight: 600
    lineHeight: 1.3
    letterSpacing: "-0.01em"
  section:
    fontFamily: "Segoe UI Variable Text, Segoe UI, system-ui, PingFang SC, Microsoft YaHei UI, sans-serif"
    fontSize: "16px"
    fontWeight: 600
    lineHeight: 1.35
  body:
    fontFamily: "Segoe UI Variable Text, Segoe UI, system-ui, PingFang SC, Microsoft YaHei UI, sans-serif"
    fontSize: "14px"
    fontWeight: 400
    lineHeight: 1.5
  label:
    fontFamily: "Segoe UI Variable Text, Segoe UI, system-ui, PingFang SC, Microsoft YaHei UI, sans-serif"
    fontSize: "12px"
    fontWeight: 600
    lineHeight: 1.5
  data:
    fontFamily: "ui-monospace, Cascadia Mono, SF Mono, Consolas, monospace"
    fontSize: "12.5px"
    fontWeight: 400
    lineHeight: 1.5
rounded:
  control: "8px"
  small: "6px"
  card: "12px"
  pill: "999px"
spacing:
  xs: "4px"
  sm: "8px"
  md: "16px"
  lg: "24px"
components:
  button-primary:
    backgroundColor: "{colors.prussian-blue}"
    textColor: "#ffffff"
    rounded: "{rounded.control}"
    height: "34px"
    padding: "0 14px"
  button-primary-hover:
    backgroundColor: "{colors.prussian-blue-hover}"
  button-secondary:
    backgroundColor: "{colors.card}"
    textColor: "{colors.ink}"
    rounded: "{rounded.control}"
    height: "34px"
    padding: "0 14px"
  card:
    backgroundColor: "{colors.card}"
    rounded: "{rounded.card}"
    padding: "16px"
  input:
    backgroundColor: "{colors.card}"
    textColor: "{colors.ink}"
    rounded: "{rounded.control}"
    height: "34px"
    padding: "0 10px"
---

# Design System: quick2api console

## Overview

**Creative North Star: "The Ledger Desk"**

The console is a working surface for one operator looking after hundreds of accounts. It borrows the look of the Cli-Proxy-API Management Center the owner pinned: a near-white page, Prussian-blue ink, a white left rail, white cards with a hairline border. Nothing on it exists to be admired; everything is a place to read a number, find the account that is wrong, and act on it. The one distinctive object is the pool bar: a single strip in which every account is counted by state, each segment as wide as its real count, each one a filter.

Density is high but ordered. Tables carry the pool, cards group the rest, and fixed spacing rhythm (4 / 8 / 16 / 24) keeps hundreds of rows legible. Colour is spent only where it means something: the accent marks selection and the primary action, and the state palette marks account state. Everything else is paper and ink.

**Key Characteristics:**
- Operate-mode product UI: standard navigation, tables, forms; familiar before inventive.
- Two themes, equal citizens: neutral light and ink dark, same structure, same tokens.
- One accent (Prussian blue) for action and selection; semantic colours only for state.
- Every state carries a text label as well as a colour.
- Chinese-first copy; CJK-capable system font stack, no webfonts (the CSP is `default-src 'self'`).

## Colors

A restrained palette: tinted neutrals, one accent, a fixed set of account-state colours.

### Primary
- **Prussian Blue** (#0e3f66): primary buttons, the active nav item, focus rings, links, selection tint, meters at normal usage. In the dark theme text and rings lift to **Night Prussian** (#5fa8de) while fills stay a deep **#1d5f8f** with near-white text.

### Neutral
- **Page** (#fafaf9): the page ground, a barely warm off-white. **Card** (#ffffff): cards, inputs, table bodies. **Sidebar** (#ffffff): the rail, separated from the page by a right-hand rule rather than a darker fill; its active item takes an 8% tint of Prussian Blue. **Wash** (#f6f6f4 secondary card, #f1f1ef hover, #eeeeec muted fill): quiet fills for hover, tags and segmented controls.
- **Ink** (#16161a), **Ink Secondary** (#4d4c52), **Ink Tertiary** (#5f5e66): text in three weights; tertiary is the quietest colour allowed for readable text (4.5:1 on every surface).
- **Rule** (#e7e5e4): the hairline between and around surfaces; **Rule Strong** (#d6d3d1) outlines inputs and floating panels.
- Dark theme: **Night Page** (#151412), **Night Card** (#16171b), **Night Sidebar** (#0a0b0d), **Night Ink** (#eeeef2).

### Account states
Seven exclusive states, each with a colour and always a label: **Available** green (#1b7d52), **Rate limited** amber (#d97706), **Session quota** ochre (#d7a414), **Monthly quota** slate blue (#6f86a6), **Subscription expired** plum (#8f5f8c), **Needs sign-in** red (#c43a2c), **Disabled** stone (#a8a59d). Monthly-quota exhaustion is the common, expected state of a large free pool, so it is the calm slate blue rather than an alarm colour; red is reserved for what needs the operator.

### Named Rules
**The Spent Colour Rule.** Colour has a job or it is paper and ink. Accent: action and selection. State colours: account state. Never decoration.

**The Label Always Rule.** A state is never carried by colour alone: the dot sits beside its name, the pool-bar segment has a legend entry with a count.

## Typography

**Font:** the platform UI stack (Segoe UI Variable / system-ui / PingFang SC / Microsoft YaHei UI) for everything; **monospace** (Cascadia Mono / SF Mono / Consolas) for ids, keys, logs and numbers that must align.

**Character:** a single quiet sans carrying headings, labels and data, so the content, not the type, is what the eye finds.

### Hierarchy
- **Title** (600, 20px, 1.3): page and login titles.
- **Section** (600, 16px / card titles 15px): card and dialog titles.
- **Body** (400, 14px, 1.5): running text; table text is 13px.
- **Label** (600, 12px): field labels, table headers, captions at 12px regular in Ink Tertiary.
- **Data** (mono, 12–12.5px, tabular figures): ids, proxies, logs, keys; all numbers use tabular figures so columns align.

### Named Rules
**The Fixed Scale Rule.** 12 / 13 / 14 / 16 / 20 px, no fluid sizes, no display faces in UI.

## Layout

A 232px left rail beside a content column capped at 1480px, 24px page padding (16/12 on phones), 16px between cards. The rail becomes an off-canvas drawer under 900px. The 56px top bar is sticky and carries the page title, pool health, auto-refresh and refresh.

Tables are the main structure. Columns drop by priority as the viewport narrows (proxy, session quota, token expiry and preload rate go first); nothing scrolls the page sideways. Filters, sort and page live in the URL so any view of the pool can be linked. Bulk actions float in a bar pinned to the bottom of the viewport, never inside the table.

## Elevation & Depth

Flat by default: surfaces are separated by a 1px border and tonal steps (sidebar < page < card), never by shadow. Only layers that float above the page carry a shadow: menus, dialogs, drawers, toasts and the bulk-action bar.

### Shadow Vocabulary
- **Floating** (`0 12px 28px rgb(22 22 26 / 0.14), 0 2px 6px rgb(22 22 26 / 0.06)`; dark: `0 14px 32px rgb(0 0 0 / 0.5), 0 2px 6px rgb(0 0 0 / 0.3)`): everything that floats.

### Named Rules
**The One Elevation Rule.** A surface has a border or a shadow, never both: cards use the border, floating layers the shadow.

## Shapes

8px for controls (buttons, inputs, selects, segmented controls, menus items 6px), 12px for cards, dialogs and the bulk bar, 999px only for small status pills and the auto-refresh toggle. The pool bar's segments are 4px-radius slabs with a 2px gap. No decorative clipping or masks.

## Components

### Buttons
- **Shape:** 34px tall (28px small), 8px radius, 13px / 500 label.
- **Primary:** Prussian-blue fill, white text; one per view.
- **Secondary:** white card fill, 1px border, ink text. **Ghost:** transparent, hover tint. **Danger / danger-ghost:** red fill / red text, used for deletions.
- **States:** hover shifts fill; pressed scales to 0.98; disabled drops to 50% and the not-allowed cursor; loading swaps the icon for a spinner and disables the button.

### Pool bar
One strip, a segment per non-empty state, `flex-grow` equal to the count, min 10px so a single account stays clickable. Hover brightens, selected states keep full strength while the rest dim to 28%. Beneath it the legend lists every state with its count; each entry toggles the same filter.

### Tables
13px text, 9px / 12px cell padding, 56px rows on the account list, sticky header in the card-2 tone, row hover tinted with the accent at 8%, selected rows tinted the same. Sortable headers show an arrow and set `aria-sort`. Numbers right-aligned in tabular figures.

### Inputs / Fields
- **Style:** 34px, 1px border-2, card fill, 8px radius; select has a custom chevron.
- **Focus:** border becomes Prussian blue with a 3px 12% ring.
- **Disabled:** muted fill, 55% opacity.

### Dialogs and drawers
Native `<dialog>`: focus trap, Esc and top-layer for free. Dialogs are 560px (440 for confirmations); the detail drawers slide from the right at 520px (760 for request detail). Backdrop is the scrim token.

### Navigation
Left rail, 14px / 500 items with an 18px icon; the active item sits on a card-colour chip in the accent. Counts live in a mono badge, turning red when accounts need sign-in. Theme switch (system / light / dark) and sign-out at the foot.

### Search results
A flat list inside a table card, one row per matching block: time, a role pill (input / reply), the block kind, the session chip, then up to three lines of the text around the first match with the match marked (`mark`: the warning colour at 30% under ink text, no outline). Rows that can open a request are buttons with the accent tint on hover; a row whose request metadata has expired is plain text with a one-line reason. A coverage line above the list always says how much of the log was searched, and a note appears when a bound cut the search short.

### Bulk-action bar
A floating 12px-radius bar centred at the bottom of the viewport once anything is selected: count, then actions. Destructive actions confirm with an explicit scope sentence ("全部 292 个匹配账号（当前筛选：…）").

## Do's and Don'ts

### Do:
- **Do** keep the accent for action and selection and the state palette for account state, and nothing else.
- **Do** put a text label beside every colour that carries state.
- **Do** state the scope of a bulk or destructive action in the confirmation, in words.
- **Do** use tabular figures and right-align every numeric column.
- **Do** put filter, sort and page in the URL.
- **Do** theme from tokens in `web/src/styles/tokens.css` and give every new colour a light and a dark value.

### Don't:
- **Don't** render one card per account; the pool is a table.
- **Don't** add a kicker or eyebrow above headings, gradient text, hard offset shadows, or a border-left accent stripe.
- **Don't** use a border and a shadow on the same surface.
- **Don't** load webfonts, scripts or images from another origin (CSP is `default-src 'self'`).
- **Don't** reach for a modal where a drawer, a row menu or an inline control does the job.
- **Don't** colour monthly-quota exhaustion as an error: it is the expected state of a large free pool.
