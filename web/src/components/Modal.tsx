import { useEffect, useRef, type ReactNode } from "react";

interface Props {
  open: boolean;
  onClose: () => void;
  className?: string;
  label: string;
  children: ReactNode;
}

/** A native <dialog>: top layer, focus trap and Esc come from the browser. Children mount only while open. */
export function Modal({ open, onClose, className, label, children }: Props) {
  const ref = useRef<HTMLDialogElement>(null);

  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) d.showModal();
    if (!open && d.open) d.close();
  }, [open]);

  return (
    <dialog
      ref={ref}
      className={className}
      aria-label={label}
      onClose={onClose}
      onClick={(e) => {
        // A click on the backdrop lands on the dialog element itself.
        if (e.target === ref.current) onClose();
      }}
    >
      {open && <div className="modal-inner">{children}</div>}
    </dialog>
  );
}

/** A side panel on the same dialog. */
export function Drawer({ open, onClose, label, children, wide }: Omit<Props, "className"> & { wide?: boolean }) {
  return (
    <Modal open={open} onClose={onClose} label={label} className={`drawer${wide ? " drawer-wide" : ""}`}>
      {children}
    </Modal>
  );
}
