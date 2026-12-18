import { useCallback, useEffect, useState } from "react";
import { Modal } from "./Modal";
import { Button, Checkbox } from "./ui";
import { t } from "../i18n";

// What version, if any, was dismissed with "don't show again". Scoped to one
// version: a new release always shows the greeting again, no matter what was
// checked before.
const DISMISSED_VERSION_KEY = "q2a_about_dismissed_version";
const REPO_URL = "https://github.com/Jinxuans/AWS-Quick2API";
const QQ_URL = "https://qm.qq.com/q/isiHUJqKRi";

export interface AboutModalState {
  open: boolean;
  close: () => void;
  openManually: () => void;
  dontShow: boolean;
  setDontShow: (v: boolean | ((prev: boolean) => boolean)) => void;
}

/**
 * Greets the operator every time Settings loads, for every version, unless
 * they dismissed that exact version with "don't show again". The "about"
 * button reopens it on demand regardless, with the box reflecting whether
 * the running version is the dismissed one.
 */
export function useAboutModal(version: string | undefined): AboutModalState {
  const [open, setOpen] = useState(false);
  const [dontShow, setDontShow] = useState(false);

  useEffect(() => {
    if (!version) return;
    if (localStorage.getItem(DISMISSED_VERSION_KEY) === version) return;
    setOpen(true);
  }, [version]);

  const close = useCallback(() => {
    if (version) {
      if (dontShow) localStorage.setItem(DISMISSED_VERSION_KEY, version);
      else if (localStorage.getItem(DISMISSED_VERSION_KEY) === version) localStorage.removeItem(DISMISSED_VERSION_KEY);
    }
    setOpen(false);
  }, [version, dontShow]);

  // Reopened by hand: the box reflects whether this exact version is the one
  // dismissed, rather than always starting unchecked.
  const openManually = useCallback(() => {
    setDontShow(!!version && localStorage.getItem(DISMISSED_VERSION_KEY) === version);
    setOpen(true);
  }, [version]);

  return { open, close, openManually, dontShow, setDontShow };
}

export function AboutModal({ open, close, dontShow, setDontShow }: AboutModalState) {
  return (
    <Modal open={open} onClose={close} className="dialog dialog-sm" label={t("关于 quick2api")}>
      <div className="dialog-head">
        <h2 className="t-section">{t("关于 quick2api")}</h2>
      </div>
      <div className="dialog-body">
        <p>{t("quick2api 是一个开源的 Amazon Quick 账号池网关：多账号调度、Web 控制台、OpenAI / Anthropic 协议兼容，免费使用。")}</p>
        <p><a href={QQ_URL} target="_blank" rel="noopener noreferrer">{t("交流群 & 反馈：加入 QQ 交流群")}</a></p>
        <p><a href={REPO_URL + "/issues"} target="_blank" rel="noopener noreferrer">{t("有问题或建议？提一个 Issue")}</a></p>
        <div className="about-dontshow">
          <Checkbox
            name="about-dont-show"
            label={t("这个版本不再自动弹出")}
            checked={dontShow}
            onChange={() => setDontShow((v) => !v)}
          />
          <span className="t-caption">{t("这个版本不再自动弹出")}</span>
        </div>
      </div>
      <div className="dialog-foot">
        <Button onClick={close}>{t("关闭")}</Button>
        <Button
          variant="primary"
          icon="star"
          onClick={() => {
            window.open(REPO_URL, "_blank", "noopener,noreferrer");
            close();
          }}
        >
          {t("去 GitHub 点个 Star")}
        </Button>
      </div>
    </Modal>
  );
}
