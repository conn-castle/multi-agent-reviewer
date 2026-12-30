import { useLayoutEffect, useRef, type ReactNode } from "react";

export default function AccountDialog(props: {
  open: boolean;
  titleId: string;
  title: ReactNode;
  eyebrow?: ReactNode;
  className?: string;
  closeLabel?: string;
  busy?: boolean;
  dismissOnBackdrop?: boolean;
  onDismiss: () => void;
  children: ReactNode;
}) {
  const { open, busy, onDismiss, closeLabel } = props;
  const ref = useRef<HTMLDialogElement>(null);
  function syncDialog() {
    const dialog = ref.current;
    if (!dialog?.isConnected || dialog.open === open) return;
    if (open) dialog.showModal();
    else dialog.close();
  }
  // A request can finish before the browser delivers a queued close event.
  useLayoutEffect(syncDialog, [open, busy]);

  const heading = <h2 id={props.titleId}>{props.title}</h2>;
  return (
    <dialog
      ref={ref}
      className={props.className}
      aria-labelledby={props.titleId}
      onCancel={(event) => {
        event.preventDefault();
        if (!busy) onDismiss();
      }}
      // Repeated Escape can force a native close even when cancellation is blocked.
      onClose={(event) => {
        if (!open || event.currentTarget.open) return;
        if (busy) syncDialog();
        else onDismiss();
      }}
      onClick={(event) => {
        if (
          !props.dismissOnBackdrop ||
          busy ||
          event.target !== event.currentTarget
        )
          return;
        const bounds = event.currentTarget.getBoundingClientRect();
        if (
          event.clientX < bounds.left ||
          event.clientX > bounds.right ||
          event.clientY < bounds.top ||
          event.clientY > bounds.bottom
        )
          onDismiss();
      }}
    >
      {open && (
        <div className="dialog-header">
          {props.eyebrow ? (
            <div>
              {props.eyebrow}
              {heading}
            </div>
          ) : (
            heading
          )}
          {closeLabel && (
            <button
              className="close"
              aria-label={closeLabel}
              disabled={busy}
              onClick={onDismiss}
            >
              ×
            </button>
          )}
        </div>
      )}
      {props.children}
    </dialog>
  );
}
