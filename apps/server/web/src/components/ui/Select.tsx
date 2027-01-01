import {
  Select as SdkSelect,
  SelectContent,
  SelectItem,
  SelectItemIndicator,
  SelectItemText,
  SelectTrigger,
  SelectValue,
} from "@ui-sdk/react/select";
import { Check, ChevronDown } from "lucide-react";
import { cn } from "@/lib/cn";

export interface SelectOption<T extends string = string> {
  value: T;
  label: string;
  disabled?: boolean;
}

export interface SelectProps<T extends string = string> {
  value?: T;
  defaultValue?: T;
  onValueChange?: (value: T) => void;
  options: ReadonlyArray<SelectOption<T>>;
  placeholder?: string;
  disabled?: boolean;
  className?: string;
  "aria-label"?: string;
}

export function Select<T extends string = string>({
  value,
  defaultValue,
  onValueChange,
  options,
  placeholder = "请选择…",
  disabled,
  className,
  "aria-label": ariaLabel,
}: SelectProps<T>) {
  return (
    <SdkSelect
      value={value}
      defaultValue={defaultValue}
      disabled={disabled}
      onValueChange={(next) => {
        if (next !== null && next !== undefined) {
          onValueChange?.(next as T);
        }
      }}
    >
      <SelectTrigger
        aria-label={ariaLabel}
        className={cn(
          "inline-flex h-9 w-full items-center justify-between gap-2 rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] px-3 text-[13px] text-[var(--color-text)] cursor-pointer transition-colors duration-150 hover:border-[var(--color-border-strong)] disabled:opacity-50 disabled:cursor-not-allowed",
          className,
        )}
      >
        <SelectValue placeholder={placeholder} className="truncate text-left" />
        <ChevronDown size={14} className="shrink-0 text-[var(--color-text-muted)]" />
      </SelectTrigger>
      <SelectContent
        sideOffset={4}
        className="z-50 min-w-[160px] overflow-hidden rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] p-1 shadow-[var(--shadow-md)]"
      >
        {options.map((opt) => (
          <SelectItem
            key={opt.value}
            value={opt.value}
            label={opt.label}
            disabled={opt.disabled}
            className="flex items-center justify-between gap-2 rounded-[var(--radius-sm)] px-2.5 py-1.5 text-[13px] text-[var(--color-text)] cursor-pointer select-none data-[highlighted]:bg-[var(--color-rail)] data-[disabled]:opacity-45"
          >
            <SelectItemText>{opt.label}</SelectItemText>
            <SelectItemIndicator className="text-[var(--color-accent)]">
              <Check size={13} />
            </SelectItemIndicator>
          </SelectItem>
        ))}
      </SelectContent>
    </SdkSelect>
  );
}
