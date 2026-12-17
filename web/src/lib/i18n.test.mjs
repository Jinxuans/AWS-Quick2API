// Guards the console's i18n: every t("…") key has an English entry, no entry is
// dead, placeholders match, nothing is built with a template literal, and no
// Chinese text is left outside t(). Run: npm test (in web/).
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync, readdirSync, statSync } from "node:fs";
import { join, relative } from "node:path";
import { fileURLToPath } from "node:url";

// fileURLToPath decodes %20 and the drive letter; a bare URL.pathname breaks on paths with spaces.
const SRC = fileURLToPath(new URL("../", import.meta.url));
const CJK = /[\u3400-\u9fff\uff00-\uffef\u3000-\u303f]/;
// Files whose Chinese is data, not UI copy: the language picker labels itself.
const ALLOW_CJK = new Set(["components/LangSwitch.tsx", "i18n/index.ts"]);

function walk(dir) {
  return readdirSync(dir).flatMap((name) => {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) return name === "lib" ? [] : walk(p);
    return /\.(tsx?|mjs)$/.test(name) ? [p] : [];
  });
}

const files = walk(SRC).filter((p) => !p.includes(`${join("i18n", "en")}`));
const rel = (p) => relative(SRC, p).replaceAll("\\", "/");

// The dictionary: one `"zh": "en",` per line.
const dict = new Map();
const dictDir = join(SRC, "i18n", "en");
for (const name of readdirSync(dictDir)) {
  if (name === "index.ts") continue;
  const lines = readFileSync(join(dictDir, name), "utf8").split(/\r?\n/);
  lines.forEach((line, i) => {
    const m = /^\s*("(?:[^"\\]|\\.)*")\s*:\s*("(?:[^"\\]|\\.)*"),?\s*$/.exec(line);
    if (!m) return;
    const key = JSON.parse(m[1]);
    assert.ok(!dict.has(key), `duplicate English entry for ${JSON.stringify(key)} (${name}:${i + 1})`);
    dict.set(key, { value: JSON.parse(m[2]), at: `${name}:${i + 1}` });
  });
}

// Every literal passed to t(): "…", '…' or a backtick string with no ${}.
const CALL = /(?<![\w.$])t\(\s*(?:"((?:[^"\\\n]|\\.)*)"|'((?:[^'\\\n]|\\.)*)'|`((?:[^`\\]|\\.)*)`)/g;
const used = new Map();
const templated = [];
for (const file of files) {
  const text = readFileSync(file, "utf8");
  for (const m of text.matchAll(CALL)) {
    const raw = m[1] ?? m[2] ?? m[3];
    if (m[3] !== undefined && m[3].includes("${")) {
      templated.push(`${rel(file)}: t(\`${m[3]}\`)`);
      continue;
    }
    const key = m[1] !== undefined ? JSON.parse(`"${raw}"`) : m[2] !== undefined ? raw.replace(/\\'/g, "'") : raw;
    if (!used.has(key)) used.set(key, rel(file));
  }
  // t(`…${x}…`) written with a non-literal first argument is caught above; so is t(a + b).
  for (const m of text.matchAll(/(?<![\w.$])t\(\s*[A-Za-z_$][\w$.]*\s*[+)]/g)) {
    if (CJK.test(text.slice(m.index, m.index + 80))) templated.push(`${rel(file)}: ${m[0]}`);
  }
}

test("no sentence is assembled from pieces", () => {
  assert.deepEqual(templated, [], "use a whole-sentence key with {name} placeholders");
});

test("every t() key has an English entry", () => {
  const missing = [...used].filter(([k]) => CJK.test(k) && !dict.has(k)).map(([k, f]) => `${f}: ${k}`);
  assert.deepEqual(missing, []);
});

test("no English entry is unused", () => {
  const dead = [...dict].filter(([k]) => !used.has(k)).map(([k, v]) => `${v.at}: ${k}`);
  assert.deepEqual(dead, []);
});

test("English entries keep the placeholders of their key", () => {
  const names = (s) => [...s.matchAll(/\{(\w+)\}/g)].map((m) => m[1]).sort().join(",");
  const bad = [...dict].filter(([k, v]) => names(k) !== names(v.value)).map(([k, v]) => `${v.at}: ${k} -> ${v.value}`);
  assert.deepEqual(bad, []);
});

test("English entries are not left in Chinese", () => {
  const bad = [...dict].filter(([, v]) => CJK.test(v.value.replace(/[“”‘’]/g, ""))).map(([k, v]) => `${v.at}: ${k}`);
  assert.deepEqual(bad, []);
});

test("no Chinese text is left outside t()", () => {
  const left = [];
  for (const file of files) {
    const r = rel(file);
    if (ALLOW_CJK.has(r)) continue;
    let text = readFileSync(file, "utf8");
    text = text.replace(/\/\*[\s\S]*?\*\//g, (c) => c.replace(/[^\n]/g, " "));
    text.split(/\r?\n/).forEach((line, i) => {
      const code = line.replace(/(^|\s)\/\/.*$/, "$1");
      if (!CJK.test(code)) return;
      // Drop what sits inside t("…") / t('…') / t(`…`), then see whether Chinese remains.
      const rest = code.replace(CALL, "");
      if (CJK.test(rest)) left.push(`${r}:${i + 1}: ${line.trim().slice(0, 100)}`);
    });
  }
  assert.deepEqual(left, [], `${left.length} line(s) still carry Chinese outside t()`);
});
