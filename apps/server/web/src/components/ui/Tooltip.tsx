import {
  Tooltip as SdkTooltip,
  TooltipContent,
  TooltipTrigger,
} from "@ui-sdk/react/tooltip";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface TooltipProps {
  content: ReactNode;
  side?: "top" | "bottom" | "left" | "right";
  sideOffset?: number;
  className?: string;
  children: ReactNode;
}

export function Tooltip({
  content,
  side = "top",
  sideOffset = 6,
  className,
  children,
}: TooltipProps) {
  return (
    <SdkTooltip>
      <TooltipTrigger render={<span className="inline-flex" />}>{children}</TooltipTrigger>
      <TooltipContent
        side={side}
        sideOffset={sideOffset}
        className={cn(
          "z-50 rounded-[var(--radius-sm)] bg-[var(--color-island-bg)] px-2.5 py-1 text-xs text-[var(--color-island-text)] shadow-[var(--shadow-md)] pointer-events-none",
          className,
        )}
      >
        {content}
      </TooltipContent>
    </SdkTooltip>
  );
}
