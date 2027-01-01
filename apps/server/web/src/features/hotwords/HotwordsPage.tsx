import { Tag } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { useRouter } from "@/lib/router";

/**
 * Phase 0 route stub for `#/hotwords`.
 * Phase 1 (#132) replaces internals inside `src/features/hotwords/` without modifying `src/app/`.
 */
export function HotwordsPage() {
  const { state } = useRouter();

  return (
    <FeaturePlaceholder
      icon={<Tag size={14} />}
      hash={state.hash}
      sectionLabel="系统设置与运维二级工作区"
      title="热词表"
      description="管理专有名词、人名与常见误识别变体词表，支持自动挖掘建议审核、即时搜索与删除后 Toast 撤销。"
      rows={[
        {
          title: "统一二级工作区导航",
          subtitle: "支持从「人物」侧栏快捷入口与设置顶部二级导航双向直达",
          badge: "Phase 0 就绪",
          badgeTone: "ok",
        },
        {
          title: "Toast 撤销回调底座",
          subtitle: "通过 useToast().show({ title, onUndo }) 在右下角深色胶囊呈现撤销操作",
          badge: "共用 Toast",
        },
      ]}
    />
  );
}
