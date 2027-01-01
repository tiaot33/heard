import {
  Radio as SdkRadio,
  RadioGroup as SdkRadioGroup,
  RadioIndicator,
} from "@ui-sdk/react/radio";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface RadioOption<T extends string = string> {
  value: T;
  label: ReactNode;
  description?: ReactNode;
  disabled?: boolean;
}

export interface RadioGroupProps<T extends string = string> {
  value?: T;
  defaultValue?: T;
  onValueChange?: (value: T) => void;
  options: ReadonlyArray<RadioOption<T>>;
  name?: string;
  disabled?: boolean;
  orientation?: "vertical" | "horizontal";
  className?: string;
  "aria-label"?: string;
}

export function RadioGroup<T extends string = string>({
  value,
  defaultValue,
  onValueChange,
  options,
  name,
  disabled,
  orientation = "vertical",
  className,
  "aria-label": ariaLabel,
}: RadioGroupProps<T>) {
  return (
    <SdkRadioGroup
      value={value}
      defaultValue={defaultValue}
      name={name}
      disabled={disabled}
      aria-label={ariaLabel}
      onValueChange={(next) => {
        if (next !== null && next !== undefined) {
          onValueChange?.(next as T);
        }
      }}
      className={cn(
        "flex gap-2.5",
        orientation === "vertical" ? "flex-col" : "flex-row flex-wrap",
        className,
      )}
    >
      {options.map((opt) => (
        <label
          key={opt.value}
          className={cn(
            "inline-flex items-start gap-2.5 cursor-pointer select-none",
            (disabled || opt.disabled) && "opacity-50 cursor-not-allowed",
          )}
        >
          <SdkRadio
            value={opt.value}
            disabled={opt.disabled}
            className="mt-0.5 inline-flex h-4 w-4 shrink-0 items-center justify-center rounded-full border border-[var(--color-border-strong)] bg-[var(--color-canvas)] transition-colors duration-150 cursor-pointer data-[checked]:border-[var(--color-accent)]"
          >
            <RadioIndicator className="h-2 w-2 rounded-full bg-[var(--color-accent)]" />
          </SdkRadio>
          <span className="flex flex-col">
            <span className="text-[13px] font-medium text-[var(--color-text)]">{opt.label}</span>
            {opt.description ? (
              <span className="text-xs text-[var(--color-text-secondary)]">{opt.description}</span>
            ) : null}
          </span>
        </label>
      ))}
    </SdkRadioGroup>
  );
}
