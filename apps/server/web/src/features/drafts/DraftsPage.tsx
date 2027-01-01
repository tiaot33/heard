import { Inbox } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { useShell } from "@/app/shell-context";
import { useRouter } from "@/lib/router";

/**
 * Phase 0 route stub for `#/drafts`.
 * Phase 1 (#132) replaces internals inside `src/features/drafts/` without modifying `src/app/`.
 */
export function DraftsPage() {
  const { state } = useRouter();
  const { pendingDraftsCount } = useShell();

  return (
    <FeaturePlaceholder
      icon={<Inbox size={14} />}
      hash={state.hash}
      sectionLabel="Phase 1 #132 模块占位"
      title="草稿审阅"
      description="集中审阅 AI 与跨场声纹匹配提交的说话人改名、标题和纪要修改草稿，支持单条与批量确认或拒绝，不篡改原始逐字稿。"
      rows={[
        {
          title: "当前待审草稿计数",
          subtitle: "顶部侧栏图标为全局唯一待审红点入口，与 GET /api/v1/drafts/count 实时同步",
          badge: `${pendingDraftsCount} 条待审`,
          badgeTone: pendingDraftsCount > 0 ? "live" : "ok",
        },
        {
          title: "音频试听与确认流",
          subtitle: "Phase 1 接入切片音频试听、Diff 对比与批量审批操作",
          badge: "Phase 1 #132",
        },
      ]}
    />
  );
}
