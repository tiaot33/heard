import { createToaster, type ToastOptions } from "@ui-sdk/react/toast";
import type { ReactNode } from "react";

export type ToastTone = "default" | "success" | "warning" | "error" | "info";

export interface NotifyOptions {
  title: string;
  description?: string;
  tone?: ToastTone;
  duration?: number;
  undoLabel?: string;
  onUndo?: () => void | Promise<void>;
  action?: {
    label: string;
    onAction: () => void | Promise<void>;
  };
}

export const appToaster = createToaster<ReactNode>({
  duration: 4500,
});

function buildToastOptions(input: string | NotifyOptions, forcedTone?: ToastTone): ToastOptions<ReactNode> {
  if (typeof input === "string") {
    return {
      title: input,
      type: forcedTone ?? "default",
    };
  }
  const action = input.action
    ? {
        label: input.action.label,
        onAction: () => input.action?.onAction(),
      }
    : input.onUndo
      ? {
          label: input.undoLabel ?? "撤销",
          onAction: () => input.onUndo?.(),
        }
      : undefined;

  return {
    title: input.title,
    description: input.description,
    type: forcedTone ?? input.tone ?? "default",
    duration: input.duration,
    action,
  };
}

export const notify = {
  show(input: string | NotifyOptions): string {
    return appToaster(buildToastOptions(input));
  },
  success(input: string | NotifyOptions): string {
    return appToaster(buildToastOptions(input, "success"));
  },
  warning(input: string | NotifyOptions): string {
    return appToaster(buildToastOptions(input, "warning"));
  },
  error(input: string | NotifyOptions): string {
    return appToaster(buildToastOptions(input, "error"));
  },
  info(input: string | NotifyOptions): string {
    return appToaster(buildToastOptions(input, "info"));
  },
  dismiss(id?: string): void {
    appToaster.dismiss(id);
  },
};

export function useToast() {
  return notify;
}
