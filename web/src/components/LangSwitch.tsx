import { getLang, setLang, type Lang } from "../i18n";

const OPTIONS: { value: Lang; label: string; title: string }[] = [
  { value: "zh", label: "中", title: "中文" },
  { value: "en", label: "EN", title: "English" },
];

/** Two-state language picker. Its labels are the languages' own names, so they are not translated. */
export function LangSwitch({ className = "" }: { className?: string }) {
  const lang = getLang();
  return (
    <div className={`lang-switch ${className}`.trim()} role="group" aria-label="Language / 语言">
      {OPTIONS.map((o) => (
        <button
          key={o.value}
          type="button"
          className={`lang-switch-btn${lang === o.value ? " active" : ""}`}
          aria-pressed={lang === o.value}
          title={o.title}
          lang={o.value === "zh" ? "zh-CN" : "en"}
          onClick={() => setLang(o.value)}
        >
          {o.label}
        </button>
      ))}
    </div>
  );
}
