import type { HTMLAttributes } from "react";
import { cn } from "@/lib/cn";

export interface CardProps extends HTMLAttributes<HTMLDivElement> {
  tone?: "default" | "wash" | "rail";
}

const TONE_CLASSES = {
  default: "bg-[var(--color-canvas)] border-[var(--color-separator)]",
  wash: "bg-[var(--color-surface-wash)] border-[var(--color-separator)]",
  rail: "bg-[var(--color-rail)] border-[var(--color-separator)]",
};

export function Card({ tone = "default", className, ...props }: CardProps) {
  return (
    <div
      className={cn(
        "rounded-[var(--radius-lg)] border p-5",
        TONE_CLASSES[tone],
        className,
      )}
      {...props}
    />
  );
}

export function CardHeader({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("mb-4 flex items-start justify-between gap-3", className)} {...props} />;
}

export function CardTitle({ className, ...props }: HTMLAttributes<HTMLHeadingElement>) {
  return (
    <h3
      className={cn("m-0 text-[15px] font-semibold tracking-[-0.015em] text-[var(--color-text)]", className)}
      {...props}
    />
  );
}

export function CardDescription({ className, ...props }: HTMLAttributes<HTMLParagraphElement>) {
  return (
    <p className={cn("m-0 mt-1 text-[13px] text-[var(--color-text-secondary)]", className)} {...props} />
  );
}
