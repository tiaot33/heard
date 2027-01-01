import type { HTMLAttributes } from "react";
import { cn } from "@/lib/cn";

export type BadgeTone = "neutral" | "ok" | "warn" | "danger" | "live";

export interface BadgeProps extends HTMLAttributes<HTMLSpanElement> {
  tone?: BadgeTone;
}

const TONE_CLASSES: Record<BadgeTone, string> = {
  neutral: "bg-[var(--color-rail)] text-[var(--color-text-secondary)] border-transparent",
  ok: "bg-[var(--color-ok-bg)] text-[var(--color-ok)] border-[var(--color-ok-border)]",
  warn: "bg-[var(--color-warn-bg)] text-[var(--color-warn)] border-[var(--color-warn-border)]",
  danger: "bg-[var(--color-danger-bg)] text-[var(--color-danger)] border-[var(--color-danger-border)]",
  live: "bg-[var(--color-live-soft)] text-[var(--color-live)] border-[var(--color-live-border)] font-semibold",
};

export function Badge({ tone = "neutral", className, ...props }: BadgeProps) {
  return (
    <span
      className={cn(
        "inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs leading-tight whitespace-nowrap tabular-nums",
        TONE_CLASSES[tone],
        className,
      )}
      {...props}
    />
  );
}
