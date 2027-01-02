import { ArrowUpRight, Upload } from "lucide-react";
import { useShell } from "@/app/shell-context";
import { useRouter } from "@/lib/router";
import { UploadWorkbench } from "./UploadWorkbench";
import "./upload.css";

/**
 * Direct route view for `#/upload`.
 * Shares the exact same external upload queue store with the global UploadDrawer.
 */
export function UploadPage() {
  const { navigate } = useRouter();
  const { openUploadDrawer } = useShell();

  return (
    <div className="upload-page-wrap">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="m-0 text-[18px] font-semibold tracking-[-0.025em] text-[#09090b]">
            批量上传音频
          </h1>
          <p className="m-0 mt-0.5 text-[12.5px] text-[#71717a]">
            支持一次拖入多个音频文件，浏览器本地计算 SHA-256 幂等去重并自动入队。
          </p>
        </div>
        <div className="flex items-center gap-2">
          <button
            type="button"
            className="upload-btn upload-btn-secondary"
            onClick={() => void navigate({ route: "ops", opsSubtab: "queue" })}
          >
            <span>查看处理队列</span>
            <ArrowUpRight size={12} aria-hidden="true" />
          </button>
          <button
            type="button"
            className="upload-btn upload-btn-secondary"
            onClick={openUploadDrawer}
          >
            <Upload size={12} aria-hidden="true" />
            <span>右侧抽屉模式</span>
          </button>
        </div>
      </div>

      <section className="upload-page-surface">
        <UploadWorkbench idPrefix="page-upload" />
      </section>
    </div>
  );
}
