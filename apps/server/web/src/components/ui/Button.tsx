import { Button as SdkButton, type ButtonProps as SdkButtonProps } from "@ui-sdk/react/button";
import { cn } from "@/lib/cn";

export type ButtonVariant = "primary" | "secondary" | "ghost" | "danger" | "pill";
export type ButtonSize = "xs" | "sm" | "md" | "lg" | "icon";

export interface ButtonProps extends Omit<SdkButtonProps, "className"> {
  variant?: ButtonVariant;
  size?: ButtonSize;
  className?: string;
}

const VARIANT_CLASSES: Record<ButtonVariant, string> = {
  primary:
    "border-0 bg-[var(--color-accent)] text-white hover:bg-[var(--color-accent-hover)] active:scale-[0.985]",
  pill:
    "border-0 rounded-full bg-[var(--color-accent)] text-white hover:bg-[var(--color-accent-hover)] active:scale-[0.985]",
  secondary:
    "border border-[var(--color-border)] bg-[var(--color-canvas)] text-[var(--color-text)] hover:border-[var(--color-border-strong)] hover:bg-[var(--color-surface-wash)]",
  ghost:
    "border border-transparent bg-transparent text-[var(--color-text-secondary)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)]",
  danger:
    "border border-[var(--color-danger-border)] bg-[var(--color-danger-bg)] text-[var(--color-danger)] hover:bg-[#fde4e6]",
};

const SIZE_CLASSES: Record<ButtonSize, string> = {
  xs: "h-7 px-2.5 text-xs rounded-[var(--radius-sm)] gap-1.5",
  sm: "h-8 px-3 text-[13px] rounded-[var(--radius-sm)] gap-1.5",
  md: "h-9 px-3.5 text-[13.5px] rounded-[var(--radius-md)] gap-2",
  lg: "h-11 px-5 text-sm rounded-full gap-2",
  icon: "h-8 w-8 p-0 rounded-[var(--radius-sm)]",
};

export function Button({
  variant = "secondary",
  size = "md",
  className,
  type = "button",
  ...props
}: ButtonProps) {
  return (
    <SdkButton
      type={type}
      className={cn(
        "inline-flex items-center justify-center font-medium cursor-pointer select-none transition-[background-color,border-color,color,transform] duration-150 disabled:opacity-50 disabled:cursor-not-allowed",
        SIZE_CLASSES[size],
        VARIANT_CLASSES[variant],
        variant === "pill" && "rounded-full",
        className,
      )}
      {...props}
    />
  );
}
