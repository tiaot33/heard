import {
  Toast,
  ToastAction,
  ToastClose,
  ToastDescription,
  ToastRegion,
  ToastTitle,
} from "@ui-sdk/react/toast";
import { AlertTriangle, CheckCircle2, Info, X, XCircle } from "lucide-react";
import { appToaster } from "@/lib/toast";
import { cn } from "@/lib/cn";

function ToastToneIcon({ type }: { type: string }) {
  switch (type) {
    case "success":
      return <CheckCircle2 size={15} className="shrink-0 text-[#4ade80]" aria-hidden="true" />;
    case "warning":
      return <AlertTriangle size={15} className="shrink-0 text-[#fbbf24]" aria-hidden="true" />;
    case "error":
      return <XCircle size={15} className="shrink-0 text-[#f87171]" aria-hidden="true" />;
    case "info":
      return <Info size={15} className="shrink-0 text-[#93c5fd]" aria-hidden="true" />;
    default:
      return null;
  }
}

export function Toaster() {
  return (
    <ToastRegion
      toaster={appToaster}
      side="bottom"
      align="end"
      maxVisible={3}
      expanded
      aria-label="操作反馈通知"
      className="heard-toast-region"
    >
      {(item) => (
        <Toast
          key={item.id}
          className={cn(
            "heard-toast-item",
            item.type === "error" && "border border-[rgba(248,113,113,0.35)]",
            item.type === "warning" && "border border-[rgba(251,191,36,0.35)]",
          )}
        >
          <ToastToneIcon type={item.type} />
          <div className="min-w-0 flex-1">
            {item.title ? <ToastTitle className="font-medium text-white" /> : null}
            {item.description ? (
              <ToastDescription className="mt-0.5 text-xs text-[var(--color-island-muted)]" />
            ) : null}
          </div>
          {item.action ? (
            <ToastAction className="shrink-0 rounded-full border-0 bg-white/15 px-2.5 py-1 text-xs font-medium text-white hover:bg-white/25 cursor-pointer" />
          ) : null}
          <ToastClose
            aria-label="关闭通知"
            className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-full border-0 bg-transparent text-[var(--color-island-muted)] hover:bg-white/10 hover:text-white cursor-pointer"
          >
            <X size={13} />
          </ToastClose>
        </Toast>
      )}
    </ToastRegion>
  );
}

export { notify, useToast, appToaster } from "@/lib/toast";
