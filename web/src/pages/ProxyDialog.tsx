import { useEffect, useState } from "react";
import { Modal } from "../components/Modal";
import { Button, Field, IconButton } from "../components/ui";
import { t } from "../i18n";
import { rich } from "./rich";

/** Sets the outbound proxy for one account or a whole selection. "" clears it, "direct" skips the global proxy. */
export function ProxyDialog({
  open, title, scope, initial, onClose, onSubmit,
}: {
  open: boolean;
  title: string;
  scope?: string;
  initial?: string;
  onClose: () => void;
  onSubmit: (proxyUrl: string) => Promise<void>;
}) {
  const [value, setValue] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    if (open) {
      setValue(initial ?? "");
      setError("");
    }
  }, [open, initial]);

  const submit = async () => {
    setBusy(true);
    setError("");
    try {
      await onSubmit(value.trim());
      onClose();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal open={open} onClose={onClose} className="dialog dialog-sm" label={title}>
      <form
        className="modal-form"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <div className="dialog-head">
          <h2 className="t-section">{title}</h2>
          <IconButton icon="x" label={t("关闭")} onClick={onClose} />
        </div>
        <div className="dialog-body">
          {scope && <p>{scope}</p>}
          <Field label={t("出口代理地址")} htmlFor="proxy-url" hint={rich(t("支持 http、https、socks5 与 socks5h。留空清除账号自己的代理，改走全局代理；填 {code} 表示直连、不走全局代理。"), { code: <code>direct</code> })}>
            <input id="proxy-url" className="mono-input" value={value} onChange={(e) => setValue(e.target.value)} placeholder="http://user:pass@host:port" autoFocus spellCheck={false} />
          </Field>
          {error && <div className="error-line" role="alert">{error}</div>}
        </div>
        <div className="dialog-foot">
          <Button onClick={onClose}>{t("取消")}</Button>
          <Button type="submit" variant="primary" loading={busy}>{t("保存")}</Button>
        </div>
      </form>
    </Modal>
  );
}
