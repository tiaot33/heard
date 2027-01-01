import { Server } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { Button } from "@/components/ui";
import { useRouter } from "@/lib/router";
import type { OpsSubtab } from "@/lib/types";

export interface OpsPageProps {
  subtab: OpsSubtab;
}

const SUBTABS: ReadonlyArray<{ id: OpsSubtab; label: string }> = [
  { id: "queue", label: "处理队列" },
  { id: "storage", label: "存储与保留" },
  { id: "compute", label: "本地推理" },
  { id: "sync", label: "拉取同步" },
];

/**
 * Phase 0 route stub for `#/ops/:subtab`.
 * Phase 1 (#133) replaces internals inside `src/features/ops/` without modifying `src/app/`.
 */
export function OpsPage({ subtab }: OpsPageProps) {
  const { state, navigate } = useRouter();

  return (
    <FeaturePlaceholder
      icon={<Server size={14} />}
      hash={state.hash}
      sectionLabel="系统设置与运维二级工作区"
      title="运维中心"
      description="统一管理处理队列与 .failed 异常音频、存储空间与自动保留策略、本地推理算力节点以及录音豆拉取同步状态。"
      actions={
        <div className="flex flex-wrap items-center gap-1.5">
          {SUBTABS.map((item) => (
            <Button
              key={item.id}
              size="xs"
              variant={subtab === item.id ? "primary" : "secondary"}
              onClick={() => void navigate({ route: "ops", opsSubtab: item.id })}
            >
              {item.label}
            </Button>
          ))}
        </div>
      }
      rows={[
        {
          title: `当前运维子视图：${SUBTABS.find((x) => x.id === subtab)?.label ?? subtab}`,
          subtitle: `URL 路由 #/ops/${subtab} 支持直达与浏览器前进/后退切换`,
          badge: "Phase 0 就绪",
          badgeTone: "ok",
        },
        {
          title: "任务队列 / 保留规则 / 本地引擎 / 同步",
          subtitle: "Phase 1 #133 在 src/features/ops/ 目录内实现完整运维功能",
          badge: "Phase 1 #133",
        },
      ]}
    />
  );
}
