import {
  Tabs as SdkTabs,
  TabsList as SdkTabsList,
  TabsPanel as SdkTabsPanel,
  TabsTab as SdkTabsTab,
} from "@ui-sdk/react/tabs";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export interface TabsProps<T extends string = string> {
  value?: T;
  defaultValue?: T;
  onValueChange?: (value: T) => void;
  className?: string;
  children: ReactNode;
}

export function Tabs<T extends string = string>({
  value,
  defaultValue,
  onValueChange,
  className,
  children,
}: TabsProps<T>) {
  return (
    <SdkTabs
      value={value}
      defaultValue={defaultValue}
      onValueChange={(next) => {
        if (next !== null && next !== undefined) {
          onValueChange?.(next as T);
        }
      }}
      className={cn("flex flex-col", className)}
    >
      {children}
    </SdkTabs>
  );
}

export interface TabsListProps {
  variant?: "segmented" | "underline";
  className?: string;
  "aria-label"?: string;
  children: ReactNode;
}

export function TabsList({
  variant = "segmented",
  className,
  "aria-label": ariaLabel,
  children,
}: TabsListProps) {
  return (
    <SdkTabsList
      aria-label={ariaLabel}
      className={cn(
        variant === "segmented"
          ? "grid auto-cols-fr grid-flow-col gap-0.5 rounded-[var(--radius-md)] bg-[rgba(17,19,24,0.055)] p-[3px]"
          : "flex items-center gap-1 border-b border-[var(--color-separator)]",
        className,
      )}
    >
      {children}
    </SdkTabsList>
  );
}

export interface TabsTriggerProps {
  value: string;
  variant?: "segmented" | "underline";
  disabled?: boolean;
  className?: string;
  children: ReactNode;
}

export function TabsTrigger({
  value,
  variant = "segmented",
  disabled,
  className,
  children,
}: TabsTriggerProps) {
  return (
    <SdkTabsTab
      value={value}
      disabled={disabled}
      className={cn(
        "cursor-pointer border-0 bg-transparent transition-[background-color,color,box-shadow] duration-150 disabled:opacity-45 disabled:cursor-not-allowed",
        variant === "segmented"
          ? "h-7 rounded-[7px] px-2.5 text-[13px] font-medium text-[var(--color-text-secondary)] hover:text-[var(--color-text)] data-[selected]:bg-[var(--color-canvas)] data-[selected]:font-semibold data-[selected]:text-[var(--color-text)] data-[selected]:shadow-[var(--shadow-sm)]"
          : "relative inline-flex h-11 items-center gap-1.5 px-3 text-[13px] font-medium text-[var(--color-text-secondary)] hover:text-[var(--color-text)] data-[selected]:font-semibold data-[selected]:text-[var(--color-text)]",
        className,
      )}
    >
      {children}
    </SdkTabsTab>
  );
}

export interface TabsContentProps {
  value: string;
  className?: string;
  children: ReactNode;
}

export function TabsContent({ value, className, children }: TabsContentProps) {
  return (
    <SdkTabsPanel value={value} className={cn("outline-none", className)}>
      {children}
    </SdkTabsPanel>
  );
}
