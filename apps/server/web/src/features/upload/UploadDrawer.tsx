import { Upload } from "lucide-react";
import { Button, Drawer } from "@/components/ui";
import { notify } from "@/lib/toast";

export interface UploadDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

/**
 * Global Upload Drawer slot mounted inside AppShell.
 * Phase 1 (#133) replaces only the internals of `src/features/upload/` — zero edits to AppShell required.
 */
export function UploadDrawer({ open, onOpenChange }: UploadDrawerProps) {
  return (
    <Drawer
      open={open}
      onOpenChange={onOpenChange}
      side="right"
      title="上传音频到收件箱"
      description="支持任意页面随时唤起，上传完成后不离开当前阅读位置。"
      footer={
        <>
          <Button variant="secondary" size="sm" onClick={() => onOpenChange(false)}>
            关闭
          </Button>
          <Button
            variant="primary"
            size="sm"
            onClick={() => {
              onOpenChange(false);
              notify.info("批量音频上传队列将在 Phase 1（#133）接入此抽屉");
            }}
          >
            知道了
          </Button>
        </>
      }
    >
      <div className="flex flex-col items-center justify-center rounded-[var(--radius-lg)] border border-dashed border-[var(--color-border-strong)] bg-[var(--color-surface-wash)] px-6 py-10 text-center">
        <span className="mb-3 inline-flex h-11 w-11 items-center justify-center rounded-full bg-[var(--color-rail)] text-[var(--color-text)]">
          <Upload size={20} />
        </span>
        <div className="text-sm font-semibold text-[var(--color-text)]">
          全局批量上传抽屉槽位已就绪
        </div>
        <p className="m-0 mt-1.5 max-w-[300px] text-xs leading-relaxed text-[var(--color-text-secondary)]">
          Phase 1（#133）将在此接入拖拽多选、来源类型预设、增量 SHA-256 去重与 POST /api/v1/ingest/upload 进度追踪。
        </p>
      </div>
    </Drawer>
  );
}
