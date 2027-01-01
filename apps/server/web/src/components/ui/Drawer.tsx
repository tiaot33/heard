import {
  Drawer as SdkDrawer,
  DrawerBackdrop,
  DrawerClose,
  DrawerContent,
  DrawerDescription,
  DrawerTitle,
  DrawerTrigger,
} from "@ui-sdk/react/drawer";
import { X } from "lucide-react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export type DrawerSide = "right" | "left" | "bottom";

export interface DrawerProps {
  open?: boolean;
  defaultOpen?: boolean;
  onOpenChange?: (open: boolean) => void;
  side?: DrawerSide;
  title?: ReactNode;
  description?: ReactNode;
  footer?: ReactNode;
  dismissible?: boolean;
  className?: string;
  children?: ReactNode;
}

export function Drawer({
  open,
  defaultOpen,
  onOpenChange,
  side = "right",
  title,
  description,
  footer,
  dismissible = true,
  className,
  children,
}: DrawerProps) {
  return (
    <SdkDrawer
      open={open}
      defaultOpen={defaultOpen}
      side={side}
      dismissible={dismissible}
      onOpenChange={(next) => onOpenChange?.(next)}
    >
      <DrawerBackdrop className="heard-backdrop" />
      <DrawerContent
        data-side={side}
        className={cn("heard-drawer-content", className)}
      >
        <div className="flex items-start justify-between gap-3 border-b border-[var(--color-separator)] px-5 py-4">
          <div className="min-w-0">
            {title ? (
              <DrawerTitle className="m-0 text-[15px] font-semibold tracking-[-0.015em] text-[var(--color-text)]">
                {title}
              </DrawerTitle>
            ) : null}
            {description ? (
              <DrawerDescription className="m-0 mt-1 text-[12.5px] text-[var(--color-text-secondary)]">
                {description}
              </DrawerDescription>
            ) : null}
          </div>
          {dismissible ? (
            <DrawerClose
              aria-label="关闭抽屉"
              className="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[var(--radius-sm)] border-0 bg-transparent text-[var(--color-text-muted)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)] cursor-pointer"
            >
              <X size={16} />
            </DrawerClose>
          ) : null}
        </div>
        <div className="heard-scroll flex-1 overflow-y-auto px-5 py-4">{children}</div>
        {footer ? (
          <div className="flex items-center justify-end gap-2 border-t border-[var(--color-separator)] bg-[var(--color-surface-wash)] px-5 py-3">
            {footer}
          </div>
        ) : null}
      </DrawerContent>
    </SdkDrawer>
  );
}

/** Alias exported as Sheet for downstream module ergonomics. */
export const Sheet = Drawer;
export type SheetProps = DrawerProps;

export {
  DrawerBackdrop,
  DrawerClose,
  DrawerContent,
  DrawerDescription,
  DrawerTitle,
  DrawerTrigger,
};
