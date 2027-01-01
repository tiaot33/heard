import { BarChart3, BookOpen } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { Button } from "@/components/ui";
import { useRouter } from "@/lib/router";

/**
 * Phase 0 route stub for `#/digests`.
 * Phase 1 (#134) replaces internals inside `src/features/digests/` without modifying `src/app/`.
 */
export function DigestsPage() {
  const { state, navigate } = useRouter();
  const period = state.query.period === "weekly" ? "weekly" : "daily";

  return (
    <FeaturePlaceholder
      icon={<BookOpen size={14} />}
      hash={state.hash}
      sectionLabel="Phase 1 #134 模块占位"
      title={period === "weekly" ? "记忆简报 · 周报" : "记忆简报 · 日报"}
      description="每日与每周语音记忆聚合摘要、核心结论、跟进待办与参与人洞察，支持一键导出 Markdown 并点击回跳原始会话。"
      actions={
        <Button
          variant="secondary"
          size="sm"
          onClick={() => void navigate({ route: "stats" })}
        >
          <BarChart3 size={14} />
          <span>进入统计看板</span>
        </Button>
      }
      rows={[
        {
          title: "URL 周期参数同步",
          subtitle: `当前周期查询参数 period=${period}，刷新或后退保持当前简报视角`,
          badge: "Phase 0 就绪",
          badgeTone: "ok",
        },
        {
          title: "侧栏插槽预留",
          subtitle: "支持通过 useRegisterRailSlot(\"digests\", ...) 注入历史简报时间轴",
          badge: "RailSlot 契约",
        },
      ]}
    />
  );
}
