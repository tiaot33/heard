import { Tag, Users } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { Button } from "@/components/ui";
import { useRouter } from "@/lib/router";

/**
 * Phase 0 route stub for `#/speakers`.
 * Phase 1 (#132) replaces internals inside `src/features/speakers/` without modifying `src/app/`.
 */
export function SpeakersPage() {
  const { state, navigate } = useRouter();

  return (
    <FeaturePlaceholder
      icon={<Users size={14} />}
      hash={state.hash}
      sectionLabel="Phase 1 #132 模块占位"
      title="说话人与声纹"
      description="管理已建档说话人资料、声纹样本核验、合并重复人物与认领跨场未归属声纹簇。"
      actions={
        <Button
          variant="secondary"
          size="sm"
          onClick={() => void navigate({ route: "hotwords" })}
        >
          <Tag size={14} />
          <span>打开热词表</span>
        </Button>
      }
      rows={[
        {
          title: "未归属声纹簇与已建档名录",
          subtitle: "侧栏人物标签已实时读取 /api/v1/speakers 与 /api/v1/voiceprint/clusters",
          badge: "Phase 0 就绪",
          badgeTone: "ok",
        },
        {
          title: "声纹样本管理与合并确认",
          subtitle: "Phase 1 复用共享 ConfirmDialog 与 Toast 撤销反馈",
          badge: "Phase 1 #132",
        },
      ]}
    />
  );
}
