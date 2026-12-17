import { useApp } from "../store";
import { Modal } from "./Modal";
import { Button, copyText } from "./ui";

/* ───────── wire types (GET /admin/config) ───────── */

export interface KeyUsageTotals {
  requests?: number;
  total_tokens?: number;
}
export interface KeyLimits {
  policy?: { name?: string; models?: string[]; expires_at?: number; daily_requests?: number; total_tokens?: number; max_concurrent?: number; rpm?: number; allowed_ips?: string[]; billing_mode?: string } | null;
  usage?: { day_requests?: number; requests?: number; tokens?: number };
  today?: KeyUsageTotals;
  month?: KeyUsageTotals;
  blocked?: string;
}
export interface KeyList {
  keys: { id: string; masked: string; limits?: KeyLimits }[];
  locked_by?: string;
  from_file?: boolean;
}

/** The billing modes of billing_mode and of a key's limits. */
export const BILLING_MODES: [string, string][] = [
  ["upstream", "上游用量"],
  ["local", "本地计数"],
];

/** The one time a freshly generated key is shown in full. */
export function NewKeyDialog({ value, onClose }: { value: string; onClose: () => void }) {
  const { toast } = useApp();
  return (
    <Modal open={!!value} onClose={onClose} className="dialog dialog-sm" label="新 Key 已生成">
      <div className="dialog-head"><h2 className="t-section">新 Key 已生成</h2></div>
      <div className="dialog-body">
        <p>这是完整 Key <strong>唯一一次</strong>显示，关闭后只能看到打码形式。请现在复制保存。</p>
        <div className="copy-row">
          <input id="new-key" name="new_key" className="mono-input" readOnly value={value} aria-label="新 Key" onFocus={(e) => e.target.select()} autoFocus />
          <Button onClick={async () => toast((await copyText(value)) ? "已复制" : "剪贴板不可用，请手动复制")}>复制</Button>
        </div>
      </div>
      <div className="dialog-foot"><Button variant="primary" onClick={onClose}>我已保存</Button></div>
    </Modal>
  );
}
