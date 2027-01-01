import {
  Combobox as SdkCombobox,
  ComboboxContent,
  ComboboxEmpty,
  ComboboxInput,
  ComboboxItem,
  ComboboxItemIndicator,
  ComboboxItemText,
  ComboboxList,
  ComboboxTrigger,
} from "@ui-sdk/react/combobox";
import { Check, ChevronDown } from "lucide-react";
import { cn } from "@/lib/cn";

export interface ComboboxOption<T extends string = string> {
  value: T;
  label: string;
  disabled?: boolean;
}

export interface ComboboxProps<T extends string = string> {
  value?: T;
  defaultValue?: T;
  onValueChange?: (value: T | null) => void;
  options: ReadonlyArray<ComboboxOption<T>>;
  placeholder?: string;
  emptyText?: string;
  disabled?: boolean;
  className?: string;
  "aria-label"?: string;
}

export function Combobox<T extends string = string>({
  value,
  defaultValue,
  onValueChange,
  options,
  placeholder = "输入搜索或选择…",
  emptyText = "无匹配项",
  disabled,
  className,
  "aria-label": ariaLabel,
}: ComboboxProps<T>) {
  return (
    <SdkCombobox
      value={value}
      defaultValue={defaultValue}
      disabled={disabled}
      onValueChange={(next) => {
        onValueChange?.((next ?? null) as T | null);
      }}
    >
      <div
        className={cn(
          "flex h-9 w-full items-center rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] pl-3 pr-1 focus-within:border-[var(--color-accent)]",
          className,
        )}
      >
        <ComboboxInput
          aria-label={ariaLabel}
          placeholder={placeholder}
          className="h-full min-w-0 flex-1 border-0 bg-transparent text-[13px] text-[var(--color-text)] outline-none placeholder:text-[var(--color-text-muted)]"
        />
        <ComboboxTrigger
          aria-label="展开选项"
          className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-[6px] border-0 bg-transparent text-[var(--color-text-muted)] hover:bg-[var(--color-surface-hover)] hover:text-[var(--color-text)] cursor-pointer"
        >
          <ChevronDown size={14} />
        </ComboboxTrigger>
      </div>
      <ComboboxContent
        sideOffset={4}
        className="z-50 max-h-60 min-w-[180px] overflow-y-auto rounded-[var(--radius-md)] border border-[var(--color-border)] bg-[var(--color-canvas)] p-1 shadow-[var(--shadow-md)]"
      >
        <ComboboxList>
          {options.map((opt) => (
            <ComboboxItem
              key={opt.value}
              value={opt.value}
              label={opt.label}
              disabled={opt.disabled}
              className="flex items-center justify-between gap-2 rounded-[var(--radius-sm)] px-2.5 py-1.5 text-[13px] text-[var(--color-text)] cursor-pointer select-none data-[highlighted]:bg-[var(--color-rail)] data-[disabled]:opacity-45"
            >
              <ComboboxItemText>{opt.label}</ComboboxItemText>
              <ComboboxItemIndicator className="text-[var(--color-accent)]">
                <Check size={13} />
              </ComboboxItemIndicator>
            </ComboboxItem>
          ))}
        </ComboboxList>
        <ComboboxEmpty className="px-2.5 py-2 text-xs text-[var(--color-text-muted)]">
          {emptyText}
        </ComboboxEmpty>
      </ComboboxContent>
    </SdkCombobox>
  );
}
