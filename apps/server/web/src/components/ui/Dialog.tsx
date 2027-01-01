import {
  Dialog as SdkDialog,
  DialogBackdrop,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
  DialogTrigger,
} from "@ui-sdk/react/dialog";
import { X } from "lucide-react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface DialogProps {
  open?: boolean;
  defaultOpen?: boolean;
  onOpenChange?: (open: boolean) => void;
  title?: ReactNode;
  description?: ReactNode;
  trigger?: ReactNode;
  footer?: ReactNode;
  dismissible?: boolean;
  className?: string;
  children?: ReactNode;
}

export function Dialog({
  open,
  defaultOpen,
  onOpenChange,
  title,
  description,
  trigger,
  footer,
  dismissible = true,
  className,
  children,
}: DialogProps) {
  return (
    <SdkDialog
      open={open}
      defaultOpen={defaultOpen}
      dismissible={dismissible}
      onOpenChange={(next) => onOpenChange?.(next)}
    >
      {trigger ? <DialogTrigger render={trigger as never} /> : null}
      <DialogBackdrop className="heard-backdrop" />
      <DialogContent className={cn("heard-dialog-content p-6", className)}>
        {title || dismissible ? (
          <div className="mb-3 flex items-start justify-between gap-3">
            <div className="min-w-0">
              {title ? (
                <DialogTitle className="m-0 text-[16px] font-semibold tracking-[-0.015em] text-[var(--color-text)]">
                  {title}
                </DialogTitle>
              ) : null}
              {description ? (
                <DialogDescription className="m-0 mt-1 text-[13px] text-[var(--color-text-secondary)]">
                  {description}
                </DialogDescription>
              ) : null}
            </div>
            {dismissible ? (
              <DialogClose
                aria-label="关闭对话框"
                className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-[var(--radius-sm)] border-0 bg-transparent text-[var(--color-text-muted)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)] cursor-pointer"
              >
                <X size={15} />
              </DialogClose>
            ) : null}
          </div>
        ) : null}
        <div>{children}</div>
        {footer ? (
          <div className="mt-5 flex items-center justify-end gap-2">{footer}</div>
        ) : null}
      </DialogContent>
    </SdkDialog>
  );
}

export {
  DialogBackdrop,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
  DialogTrigger,
};
