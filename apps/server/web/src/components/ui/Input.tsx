import { Input as SdkInput } from "@ui-sdk/react/input";
import type { ComponentPropsWithoutRef } from "react";
import { cn } from "@/lib/cn";

export interface InputProps extends Omit<ComponentPropsWithoutRef<typeof SdkInput>, "className"> {
  className?: string;
  mono?: boolean;
}

export function Input({ className, mono = false, ...props }: InputProps) {
  return (
    <SdkInput
      className={cn(
        "h-10 w-full rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] px-3 text-sm text-[var(--color-text)] placeholder:text-[var(--color-text-muted)] transition-colors duration-150 focus:border-[var(--color-accent)] disabled:opacity-50",
        mono && "font-mono-code",
        className,
      )}
      {...props}
    />
  );
}
