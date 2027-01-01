import {
  Menu as SdkMenu,
  MenuContent,
  MenuItem,
  MenuSeparator,
  MenuTrigger,
} from "@ui-sdk/react/menu";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface DropdownMenuItem {
  id: string;
  label: string;
  icon?: ReactNode;
  shortcut?: string;
  destructive?: boolean;
  disabled?: boolean;
  onSelect: () => void;
  separatorBefore?: boolean;
}

export interface DropdownMenuProps {
  trigger: ReactNode;
  items: ReadonlyArray<DropdownMenuItem>;
  align?: "start" | "center" | "end";
  sideOffset?: number;
  className?: string;
  triggerClassName?: string;
  "aria-label"?: string;
}

export function DropdownMenu({
  trigger,
  items,
  align = "end",
  sideOffset = 6,
  className,
  triggerClassName,
  "aria-label": ariaLabel,
}: DropdownMenuProps) {
  return (
    <SdkMenu>
      <MenuTrigger
        aria-label={ariaLabel}
        className={cn(
          "inline-flex items-center justify-center rounded-[var(--radius-sm)] border-0 bg-transparent cursor-pointer",
          triggerClassName,
        )}
      >
        {trigger}
      </MenuTrigger>
      <MenuContent
        align={align}
        sideOffset={sideOffset}
        className={cn(
          "z-50 min-w-[180px] rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] p-1 shadow-[var(--shadow-md)]",
          className,
        )}
      >
        {items.map((item) => (
          <div key={item.id}>
            {item.separatorBefore ? (
              <MenuSeparator className="my-1 h-px bg-[var(--color-separator)]" />
            ) : null}
            <MenuItem
              value={item.id}
              label={item.label}
              disabled={item.disabled}
              destructive={item.destructive}
              onSelect={() => item.onSelect()}
              className={cn(
                "flex items-center justify-between gap-3 rounded-[var(--radius-sm)] px-2.5 py-1.5 text-[13px] cursor-pointer select-none data-[highlighted]:bg-[var(--color-rail)] data-[disabled]:opacity-45",
                item.destructive ? "text-[var(--color-danger)]" : "text-[var(--color-text)]",
              )}
            >
              <span className="inline-flex items-center gap-2">
                {item.icon ? <span className="shrink-0 opacity-80">{item.icon}</span> : null}
                <span>{item.label}</span>
              </span>
              {item.shortcut ? (
                <span className="font-mono-code text-[11px] text-[var(--color-text-muted)]">
                  {item.shortcut}
                </span>
              ) : null}
            </MenuItem>
          </div>
        ))}
      </MenuContent>
    </SdkMenu>
  );
}
