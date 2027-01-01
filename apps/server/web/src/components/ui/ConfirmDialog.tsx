import {
  AlertDialog,
  AlertDialogBackdrop,
  AlertDialogClose,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogTitle,
} from "@ui-sdk/react/alert-dialog";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface ConfirmDialogProps {
  open: boolean;
  onOpenChange?: (open: boolean) => void;
  title: ReactNode;
  description?: ReactNode;
  confirmLabel?: string;
  cancelLabel?: string;
  tone?: "default" | "danger";
  onConfirm: () => void | Promise<void>;
  onCancel?: () => void;
}

export function ConfirmDialog({
  open,
  onOpenChange,
  title,
  description,
  confirmLabel = "确认",
  cancelLabel = "取消",
  tone = "default",
  onConfirm,
  onCancel,
}: ConfirmDialogProps) {
  return (
    <AlertDialog
      open={open}
      onOpenChange={(next, details) => {
        onOpenChange?.(next);
        if (!next && details.returnValue !== "confirm") {
          onCancel?.();
        }
      }}
    >
      <AlertDialogBackdrop className="heard-backdrop" />
      <AlertDialogContent className="heard-dialog-content p-6">
        <AlertDialogTitle className="m-0 text-[16px] font-semibold tracking-[-0.015em] text-[var(--color-text)]">
          {title}
        </AlertDialogTitle>
        {description ? (
          <AlertDialogDescription className="m-0 mt-2 text-[13.5px] leading-relaxed text-[var(--color-text-secondary)]">
            {description}
          </AlertDialogDescription>
        ) : null}
        <div className="mt-5 flex items-center justify-end gap-2">
          <AlertDialogClose
            value="cancel"
            className="inline-flex h-9 items-center justify-center rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] px-3.5 text-[13px] font-medium text-[var(--color-text)] hover:bg-[var(--color-surface-wash)] cursor-pointer"
          >
            {cancelLabel}
          </AlertDialogClose>
          <AlertDialogClose
            value="confirm"
            action={() => onConfirm()}
            className={cn(
              "inline-flex h-9 items-center justify-center rounded-[var(--radius-md)] border-0 px-4 text-[13px] font-medium cursor-pointer transition-colors duration-150",
              tone === "danger"
                ? "bg-[var(--color-danger)] text-white hover:bg-[#b01824]"
                : "bg-[var(--color-accent)] text-white hover:bg-[var(--color-accent-hover)]",
            )}
          >
            {confirmLabel}
          </AlertDialogClose>
        </div>
      </AlertDialogContent>
    </AlertDialog>
  );
}
