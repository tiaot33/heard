import {
  Checkbox as SdkCheckbox,
  CheckboxIndicator,
} from "@ui-sdk/react/checkbox";
import { Check, Minus } from "lucide-react";
import { useId, type ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface CheckboxProps {
  id?: string;
  name?: string;
  checked?: boolean | "indeterminate";
  defaultChecked?: boolean | "indeterminate";
  onCheckedChange?: (checked: boolean) => void;
  disabled?: boolean;
  label?: ReactNode;
  description?: ReactNode;
  className?: string;
  "aria-label"?: string;
}

export function Checkbox({
  id,
  name,
  checked,
  defaultChecked,
  onCheckedChange,
  disabled,
  label,
  description,
  className,
  "aria-label": ariaLabel,
}: CheckboxProps) {
  const generatedId = useId();
  const controlId = id ?? generatedId;

  const control = (
    <SdkCheckbox
      id={controlId}
      name={name}
      checked={checked}
      defaultChecked={defaultChecked}
      disabled={disabled}
      aria-label={ariaLabel}
      onCheckedChange={(next) => {
        onCheckedChange?.(next === true);
      }}
      className={cn(
        "mt-0.5 inline-flex h-4 w-4 shrink-0 items-center justify-center rounded-[4px] border border-[var(--color-border-strong)] bg-[var(--color-canvas)] text-white transition-colors duration-150 cursor-pointer",
        "data-[checked]:border-[var(--color-accent)] data-[checked]:bg-[var(--color-accent)]",
        "data-[indeterminate]:border-[var(--color-accent)] data-[indeterminate]:bg-[var(--color-accent)]",
        "disabled:opacity-50 disabled:cursor-not-allowed",
        !label && !description && className,
      )}
    >
      <CheckboxIndicator className="inline-flex items-center justify-center">
        {checked === "indeterminate" ? <Minus size={11} strokeWidth={2.5} /> : <Check size={11} strokeWidth={2.5} />}
      </CheckboxIndicator>
    </SdkCheckbox>
  );

  if (!label && !description) {
    return control;
  }

  return (
    <div
      className={cn(
        "inline-flex items-start gap-2.5",
        disabled && "opacity-60 cursor-not-allowed",
        className,
      )}
    >
      {control}
      <label
        htmlFor={controlId}
        className={cn(
          "flex flex-col select-none",
          disabled ? "cursor-not-allowed" : "cursor-pointer",
        )}
      >
        {label ? <span className="text-[13px] font-medium text-[var(--color-text)]">{label}</span> : null}
        {description ? (
          <span className="mt-0.5 text-xs leading-relaxed text-[var(--color-text-secondary)]">
            {description}
          </span>
        ) : null}
      </label>
    </div>
  );
}
