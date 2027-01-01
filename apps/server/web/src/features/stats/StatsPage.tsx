import { BarChart3 } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { useRouter } from "@/lib/router";

/**
 * Phase 0 route stub for `#/stats`.
 * Phase 1 (#134) replaces internals inside `src/features/stats/` without modifying `src/app/`.
 */
export function StatsPage() {
  const { state } = useRouter();

  return (
    <FeaturePlaceholder
      icon={<BarChart3 size={14} />}
      hash={state.hash}
      sectionLabel="Phase 1 #134 模块占位"
      title="统计看板"
      description="滚动近 24 小时 / 近 7 天 / 近 30 天语音总时长、本人发言占比、来源分布与高频标签洞察。"
      rows={[
        {
          title: "滚动窗口接口契约",
          subtitle: "复用 GET /api/v1/stats?granularity=24h|7d|30d&timezone=...",
          badge: "API 已对齐",
          badgeTone: "ok",
        },
        {
          title: "URL 下钻跳转",
          subtitle: "点击来源或标签可直接带参数跳转至 #/sessions?tag=...",
          badge: "Hash 路由就绪",
        },
      ]}
    />
  );
}
