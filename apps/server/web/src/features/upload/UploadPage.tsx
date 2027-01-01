import { Upload } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { useShell } from "@/app/shell-context";
import { Button } from "@/components/ui";
import { useRouter } from "@/lib/router";

/**
 * Fallback route view when directly visiting `#/upload`.
 * AppShell automatically opens the global UploadDrawer for `#/upload` as well.
 */
export function UploadPage() {
  const { state } = useRouter();
  const { openUploadDrawer } = useShell();

  return (
    <FeaturePlaceholder
      icon={<Upload size={14} />}
      hash={state.hash}
      sectionLabel="全局上传入口兼容路由"
      title="批量上传音频"
      description="支持通过侧栏/顶栏「上传」按钮在任意页面唤起右侧上传抽屉，同时兼容直接访问 #/upload 路由。"
      actions={
        <Button variant="pill" size="sm" onClick={openUploadDrawer}>
          <Upload size={14} />
          <span>打开上传抽屉</span>
        </Button>
      }
      rows={[
        {
          title: "统一上传槽位",
          subtitle: "Phase 1 #133 只需替换 src/features/upload/ 内部实现即可全局生效",
          badge: "Phase 0 就绪",
          badgeTone: "ok",
        },
      ]}
    />
  );
}
