import { Plus } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Drawer } from "@/components/ui";
import { UploadWorkbench } from "./UploadWorkbench";
import "./upload.css";

export interface UploadDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

function useIsMobileViewport(): boolean {
  const [isMobile, setIsMobile] = useState(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return false;
    }
    return window.matchMedia("(max-width: 767px)").matches;
  });

  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mql = window.matchMedia("(max-width: 767px)");
    const onChange = (evt: MediaQueryListEvent) => setIsMobile(evt.matches);
    setIsMobile(mql.matches);
    mql.addEventListener("change", onChange);
    return () => mql.removeEventListener("change", onChange);
  }, []);

  return isMobile;
}

/**
 * Global non-blocking multi-file Upload Drawer mounted inside AppShell.
 * Renders as a 460px right slide-over on desktop and a bottom sheet on mobile (390×844).
 */
export function UploadDrawer({ open, onOpenChange }: UploadDrawerProps) {
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const isMobile = useIsMobileViewport();

  return (
    <Drawer
      open={open}
      onOpenChange={onOpenChange}
      side={isMobile ? "bottom" : "right"}
      title="上传音频到收件箱"
      description="支持多文件批量上传，不中断当前阅读 · 浏览器内计算 SHA-256 幂等去重"
      footer={
        <div className="upload-drawer-foot">
          <button
            type="button"
            className="upload-btn upload-btn-ghost"
            onClick={() => fileInputRef.current?.click()}
          >
            <Plus size={12} aria-hidden="true" />
            <span>继续添入</span>
          </button>
          <button
            type="button"
            className="upload-btn upload-btn-secondary"
            onClick={() => onOpenChange(false)}
          >
            后台保持
          </button>
        </div>
      }
    >
      <UploadWorkbench
        fileInputRef={fileInputRef}
        idPrefix="drawer-upload"
        onNavigateAway={() => onOpenChange(false)}
      />
    </Drawer>
  );
}
