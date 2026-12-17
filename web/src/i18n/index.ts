import en from "./en";

/**
 * Console i18n. The Chinese text is the key: `t("添加账号")` is the Chinese
 * string itself in zh and its entry in `./en/*.ts` in en. A key with no entry
 * falls back to the Chinese, so a missing translation shows, never breaks.
 *
 * Interpolate with `{name}` placeholders: `t("...{n}...", { n })`. Never
 * build a sentence from pieces or with a template literal: word order differs
 * between the languages, so the whole sentence is the key.
 *
 * The language is fixed for the life of the page: switching it stores the
 * choice and reloads, so `t` is a plain function that may be called anywhere,
 * including module-level constants and format.ts, and nothing needs to
 * subscribe to a language change.
 */
export type Lang = "zh" | "en";

const STORAGE_KEY = "q2a_lang";

function detect(): Lang {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    if (saved === "zh" || saved === "en") return saved;
  } catch {
    /* storage blocked: fall through to the browser language */
  }
  return (navigator.language || "").toLowerCase().startsWith("zh") ? "zh" : "en";
}

const current: Lang = detect();
const warned = new Set<string>();

export function getLang(): Lang {
  return current;
}

/** Stores the language and reloads the page into it. */
export function setLang(next: Lang) {
  if (next === current) return;
  try {
    localStorage.setItem(STORAGE_KEY, next);
  } catch {
    /* without storage the reload would come back in the old language */
    return;
  }
  location.reload();
}

export type Vars = Record<string, string | number>;

export function t(key: string, vars?: Vars): string {
  let text = key;
  if (current === "en") {
    const hit = en[key];
    if (hit !== undefined) text = hit;
    else if (import.meta.env.DEV && !warned.has(key)) {
      warned.add(key);
      console.warn(`[i18n] no English for: ${key}`);
    }
  }
  if (!vars) return text;
  return text.replace(/\{(\w+)\}/g, (whole, name: string) => (name in vars ? String(vars[name]) : whole));
}

/** BCP 47 tag for Intl and toLocale*String in the current language. */
export function locale(): string {
  return current === "zh" ? "zh-CN" : "en-US";
}

document.documentElement.lang = current === "zh" ? "zh-CN" : "en";
document.title = t("quick2api · 控制台");
